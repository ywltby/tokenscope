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

func TestIdentityFixtureUsesAllFiveIsolatedAdapters(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	source, err := writeIdentityFixture(root, true)
	if err != nil {
		t.Fatal(err)
	}
	service := report.NewService(report.ServiceConfig{})
	defer service.Close()
	dc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	opts := report.SummaryOptions{
		DataDir: filepath.Join(root, "tokenscope"), AcceptanceRoot: root,
		Discovery: &dc, By: aggregate.ByProject, AsOf: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
	}
	handle, err := service.QueryBegin(t.Context(), opts, true)
	if err != nil {
		t.Fatal(err)
	}
	view, err := service.QuerySummary(t.Context(), handle.QueryID)
	if err != nil || view.Totals.Requests != 21 {
		t.Fatalf("fixture baseline: %+v, %v", view, err)
	}
	var sameLabel int
	for _, group := range view.Groups {
		if group.Label != nil && *group.Label == "tokenscope" {
			sameLabel++
		}
	}
	if sameLabel != 2 {
		t.Fatalf("project label should match two different persisted roots: %+v", view.Groups)
	}
	rows, err := service.QueryEvents(t.Context(), handle.QueryID, query.EventFilter{})
	if err != nil || rows.Total != 21 {
		t.Fatalf("details: %+v, %v", rows, err)
	}
	seen := make(map[string]int)
	for _, row := range rows.Rows {
		seen[row.Agent.String()]++
	}
	for app, n := range map[string]int{"claude-code": 8, "codex": 2, "workbuddy": 3, "workbuddy-ai": 3, "antigravity-cli": 5} {
		if seen[app] != n {
			t.Errorf("%s: got %d requests, want %d", app, seen[app], n)
		}
	}
	if filepath.Dir(source) != filepath.Join(root, "sources", "claude", "projects", "-acceptance-workspace-tokenscope") ||
		!slices.ContainsFunc(rows.Rows, func(row query.EventRow) bool { return row.Model == "Claude_Opus_5.5" }) {
		t.Errorf("fixture does not exercise legacy spelling or standard discovery: %s", source)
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
