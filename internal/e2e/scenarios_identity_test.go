//go:build windows

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func holdBusinessFile(t *testing.T, path string) func() {
	t.Helper()
	wide, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(wide, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			if err := windows.CloseHandle(h); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(release)
	return release
}

func TestBusinessSettingWaitsForRealWindowsRangeLock(t *testing.T) {
	file := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	body := []byte("collect_interval_secs = 5\n")
	if err := writeBusinessFixtureFile(file, body); err != nil {
		t.Fatal(err)
	}
	// Use a byte-range lock to make the read itself fail, regardless of how the
	// filesystem handles a second shared read open. The rename test below
	// exercises ERROR_SHARING_VIOLATION on the directory operation separately.
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			if err := f.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(release)
	var offset windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, uint32(len(body)), 0, &offset); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(file); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("fixture did not impose a real byte-range lock: %v", err)
	}
	timer := time.AfterFunc(150*time.Millisecond, release)
	defer timer.Stop()
	p, err := loadBusinessSettings(t.Context(), file)
	if err != nil || p.CollectIntervalSecs == nil || *p.CollectIntervalSecs != 5 {
		t.Fatalf("setting must become readable after the transient lock: %+v, %v", p.CollectIntervalSecs, err)
	}
}

func TestBusinessFixtureMoveWaitsForRealWindowsSharingLock(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	from, to := filepath.Join(root, "pricing-status-fail"), filepath.Join(root, "held-pricing-status-fail")
	if err := writeBusinessFixtureFile(from, []byte("marker")); err != nil {
		t.Fatal(err)
	}
	release := holdBusinessFile(t, from)
	if err := os.Rename(from, to); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("fixture did not impose a real share lock: %v", err)
	}
	timer := time.AfterFunc(150*time.Millisecond, release)
	defer timer.Stop()
	if err := businessMoveFixture(t.Context(), from, to); err != nil {
		t.Fatalf("fixture move must complete after the transient lock: %v", err)
	}
	if body, err := os.ReadFile(to); err != nil || string(body) != "marker" {
		t.Fatalf("moved fixture bytes: %q, %v", body, err)
	}
}

func TestIdentityFixtureUsesAllSixIsolatedAdapters(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	source, err := writeIdentityFixture(root, true)
	if err != nil {
		t.Fatal(err)
	}
	pricePath := filepath.Join(root, "tokenscope", "pricing.toml")
	if err := writeBusinessFixtureFile(pricePath, []byte(businessAntigravityPricing)); err != nil {
		t.Fatal(err)
	}
	service := report.NewService(report.ServiceConfig{})
	defer service.Close()
	dc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	opts := report.SummaryOptions{
		DataDir: filepath.Join(root, "tokenscope"), AcceptanceRoot: root,
		PricingPaths: pricing.SourcePaths{External: pricePath},
		Discovery:    &dc, By: aggregate.ByProject, AsOf: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
	}
	handle, err := service.QueryBegin(t.Context(), opts, true)
	if err != nil {
		t.Fatal(err)
	}
	view, err := service.QuerySummary(t.Context(), handle.QueryID)
	if err != nil || view.Totals.Requests != 23 {
		t.Fatalf("fixture baseline: %+v, %v", view, err)
	}
	var sameLabel int
	sharedProject := false
	for _, group := range view.Groups {
		if group.Label != nil && *group.Label == "tokenscope" {
			sameLabel++
		}
		if group.Key == businessProjectC {
			sharedProject = true
			if group.Requests != 16 || len(group.Agents) != 6 ||
				!slices.Contains(group.Agents, "claude-code") || !slices.Contains(group.Agents, "codex") ||
				!slices.Contains(group.Agents, "workbuddy") || !slices.Contains(group.Agents, "workbuddy-ai") ||
				!slices.Contains(group.Agents, "antigravity-cli") || !slices.Contains(group.Agents, "codebuddy-cli") {
				t.Fatalf("shared project must contain sixteen requests from all six apps: %+v", group)
			}
		}
	}
	if sameLabel != 2 || !sharedProject {
		t.Fatalf("project label should match two different persisted roots: %+v", view.Groups)
	}
	rows, err := service.QueryEvents(t.Context(), handle.QueryID, query.EventFilter{})
	if err != nil || rows.Total != 23 {
		t.Fatalf("details: %+v, %v", rows, err)
	}
	seen := make(map[string]int)
	for _, row := range rows.Rows {
		seen[row.Agent.String()]++
	}
	for app, n := range map[string]int{"claude-code": 8, "codex": 2, "workbuddy": 3, "workbuddy-ai": 3, "antigravity-cli": 5, "codebuddy-cli": 2} {
		if seen[app] != n {
			t.Errorf("%s: got %d requests, want %d", app, seen[app], n)
		}
	}
	if filepath.Dir(source) != filepath.Join(root, "sources", "claude", "projects", "-acceptance-workspace-tokenscope") ||
		!slices.ContainsFunc(rows.Rows, func(row query.EventRow) bool { return row.Model == "Claude_Opus_5.5" }) {
		t.Errorf("fixture does not exercise legacy spelling or standard discovery: %s", source)
	}
	assertIdentityAntigravityEvents(t, rows.Rows)
	service.Release(handle.QueryID)
	agent := model.AntigravityCLI
	opts.Agent, opts.By = &agent, aggregate.ByModel
	handle, err = service.QueryBegin(t.Context(), opts, false)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Release(handle.QueryID)
	view, err = service.QuerySummary(t.Context(), handle.QueryID)
	if err != nil || view.Totals.Requests != 5 || view.Totals.Tokens.Input.String() != "110" ||
		view.Totals.Tokens.Output.String() != "38" || view.Totals.Tokens.CacheWrite.String() != "5" ||
		view.Totals.Tokens.CacheRead.String() != "26" {
		t.Fatalf("Antigravity fresh buckets: %+v, %v", view.Totals, err)
	}
	if !slices.ContainsFunc(view.Groups, func(g aggregate.Group) bool {
		return g.Key == "unknown" && g.Requests == 1 && g.UnknownPricing && g.TotalCostUSD == nil &&
			g.Label != nil && *g.Label == "unknown"
	}) {
		t.Fatalf("unknown model must remain unpriced despite provider/unknown: %+v", view.Groups)
	}
	unknown := model.UnknownProject
	drill, err := service.QueryEvents(t.Context(), handle.QueryID, query.EventFilter{Project: &unknown})
	if err != nil || drill.Total != 1 || len(drill.Rows) != 1 || drill.Rows[0].SessionID != "agy-fixture-unmapped" ||
		drill.Rows[0].Project != unknown || drill.Rows[0].SessionInitialCWD != nil || drill.Rows[0].EventCWD != nil {
		t.Fatalf("unmapped project drill fabricated a workspace: %+v, %v", drill, err)
	}
}

func assertIdentityAntigravityEvents(t *testing.T, rows []query.EventRow) {
	t.Helper()
	expected := []struct {
		session, record, model, project       string
		tokens                                [4]string
		cost, inputCost, outputCost, readCost string
	}{
		{"agy-fixture-main", "1", "synthetic-agy-model-high", businessProjectC, [4]string{"40", "20", "0", "10"}, "0.00015", "0.00008", "0.00006", "0.00001"},
		{"agy-fixture-main", "3", "synthetic-agy-model-high", businessProjectC, [4]string{"9", "2", "0", "3"}, "0.000027", "0.000018", "0.000006", "0.000003"},
		{"agy-fixture-main", "4", "agy-fixture-explicit", businessProjectC, [4]string{"31", "5", "0", "2"}, "", "", "", ""},
		{"agy-fixture-child", "0", "unknown", businessProjectC, [4]string{"13", "7", "0", "11"}, "", "", "", ""},
		{"agy-fixture-unmapped", "0", "agy-fixture-explicit", model.UnknownProject, [4]string{"17", "4", "5", "0"}, "", "", "", ""},
	}
	for _, want := range expected {
		matched := slices.IndexFunc(rows, func(row query.EventRow) bool {
			return row.Agent == model.AntigravityCLI && row.SessionID == want.session && row.RecordID == want.record
		})
		if matched < 0 {
			t.Fatalf("missing Antigravity request %s/%s", want.session, want.record)
		}
		row := rows[matched]
		if row.Model != want.model || row.Project != want.project ||
			[4]string{row.Input.String(), row.Output.String(), row.CacheWrite.String(), row.CacheRead.String()} != want.tokens {
			t.Fatalf("Antigravity request changed identity or fresh buckets: %+v, want %+v", row, want)
		}
		if want.project == model.UnknownProject {
			if row.SessionInitialCWD != nil || row.EventCWD != nil {
				t.Fatalf("unmapped request acquired a workspace: %+v", row)
			}
		} else if row.SessionInitialCWD == nil || row.EventCWD == nil ||
			*row.SessionInitialCWD != businessProjectC || *row.EventCWD != businessProjectC {
			t.Fatalf("known workspace was not preserved: %+v", row)
		}
		if want.cost == "" {
			if row.CostUSD != nil || row.CostBreakdown != nil {
				t.Fatalf("unpriced request acquired a cost or breakdown: %+v", row)
			}
			continue
		}
		if row.CostUSD == nil || row.CostUSD.String() != want.cost || row.CostBreakdown == nil ||
			row.CostBreakdown.CostUSD.String() != want.cost || !row.CostBreakdown.Complete {
			t.Fatalf("priced request lost its exact fee and complete breakdown: %+v", row)
		}
		for kind, amount := range map[pricing.CostLineKind]string{
			pricing.CostInput: want.inputCost, pricing.CostOutput: want.outputCost, pricing.CostCacheRead: want.readCost,
		} {
			if !slices.ContainsFunc(row.CostBreakdown.Lines, func(line query.EventCostLine) bool {
				return line.Kind == kind && line.Priced && !line.Overflow && line.Subtotal.String() == amount
			}) {
				t.Fatalf("missing exact %s charge %s: %+v", kind, amount, row.CostBreakdown)
			}
		}
	}
}

func TestLegacyDrillFixtureCrossesNativePageBoundary(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	if err := writeLegacyDrillFixture(root); err != nil {
		t.Fatal(err)
	}
	dc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	service := report.NewService(report.ServiceConfig{})
	defer service.Close()
	handle, err := service.QueryBegin(t.Context(), report.SummaryOptions{
		DataDir: filepath.Join(root, "tokenscope"), AcceptanceRoot: root, Discovery: &dc, By: aggregate.ByModel,
		AsOf: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	old := "Claude_Opus_5.5"
	limit := 200
	filter := query.EventFilter{Model: &old, Limit: &limit}
	first, err := service.QueryEventsWithLegacyModel(t.Context(), handle.QueryID, filter)
	if err != nil || first.Total != 216 || len(first.Rows) != 200 || first.Rows[199].Cursor == "" ||
		first.ModelFilterMigration == nil || first.ModelFilterMigration.To == nil || *first.ModelFilterMigration.To != "claudeopus55" {
		t.Fatalf("migration must resolve a canonical key and a first cursor: total=%d, rows=%d, migration=%+v, err=%v",
			first.Total, len(first.Rows), first.ModelFilterMigration, err)
	}
	filter.Before = &first.Rows[199].Cursor
	filter.Model = first.ModelFilterMigration.To
	second, err := service.QueryEvents(t.Context(), handle.QueryID, filter)
	if err != nil || len(second.Rows) != 16 || second.Rows[15].RecordID != "legacy-model-000" {
		t.Fatalf("oldest model request must arrive in page two: %+v, %v", second, err)
	}
}

func TestIdentitySourceDisableWaitsForSavedSwitchBeforeReadingDisk(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	c := &Case{Ctx: ctx, Data: dir}
	path := uiSettingsPath(c)
	if err := writeBusinessFixtureFile(path, []byte("[sources.claude]\nenabled = true\n")); err != nil {
		t.Fatal(err)
	}
	wide, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := filepath.Join(dir, "a.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: endpoint, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	done := make(chan error, 1)
	go func() {
		var held windows.Handle
		defer func() {
			if held != 0 {
				_ = windows.CloseHandle(held)
			}
		}()
		pressed, observedSaving := false, false
		node := Node{ID: "claude", Role: "switch", Label: "Claude Code", Actions: []string{"press"},
			Bounds: Rect{X: 100, Y: 100, Width: 40, Height: 22}}
		window := Window{ID: 1, Kind: "content", Visible: true, ContentBounds: Rect{Width: 1280, Height: 820}}
		handle := func(conn net.Conn) error {
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
				return err
			}
			var req struct {
				ID     uint64
				Method string
				Params map[string]any
			}
			if err := json.NewDecoder(conn).Decode(&req); err != nil {
				return err
			}
			var result any = struct{}{}
			switch req.Method {
			case "windows":
				result = map[string]any{"windows": []Window{window}}
			case "input", "act":
				if pressed || req.Method == "act" && (req.Params["id"] != node.ID || req.Params["action"] != "press") {
					return fmt.Errorf("unexpected switch request: %+v", req)
				}
				lock, err := windows.CreateFile(wide, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
				if err != nil {
					return err
				}
				held, pressed = lock, true
			case "tree":
				switch {
				case !pressed:
					node.States = []string{"checked"}
				case !observedSaving:
					// The new value is visible optimistically, but reading
					// settings while saving would contend with replacement.
					node.States = []string{"disabled"}
					observedSaving = true
				case held != 0:
					if err := windows.CloseHandle(held); err != nil {
						return err
					}
					held = 0
					if err := settings.Update(path, func(p *settings.Settings) error {
						claude := p.SourceConfig(model.ClaudeCode)
						claude.Enabled = false
						p.Sources.Claude = &claude
						return nil
					}); err != nil {
						return err
					}
					node.States = nil
				}
				result = Tree{Window: window.ID, Nodes: []Node{node}}
			default:
				return fmt.Errorf("unexpected automation method: %s", req.Method)
			}
			return json.NewEncoder(conn).Encode(map[string]any{"id": req.ID, "result": result})
		}
		for {
			conn, err := listener.Accept()
			if err == nil {
				err = handle(conn)
			}
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					err = nil
				}
				done <- err
				return
			}
		}
	}()
	defer func() {
		_ = listener.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	s := &Session{Client: NewClient(endpoint, time.Second), Case: c, Window: 1}
	if err := businessDisableClaudeSource(s); err != nil {
		t.Fatalf("source toggle must first await the enabled unchecked switch, then inspect the durable value: %v", err)
	}
}
