package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPricingNoticeExpandsGroupedWarnings(t *testing.T) {
	const want = "models.dev is not ready. Existing prices are still used."
	bounds := Rect{Width: 320, Height: 24}
	expanded := false
	s := costTestSession(t, func(req costTestRequest) (any, error) {
		switch req.Method {
		case "tree":
			nodes := []Node{
				{ID: "unrelated", Role: "text", Label: want, Bounds: bounds},
				{ID: "bar", Role: "status", Label: "Source changed · 2 notices", Bounds: bounds},
			}
			if expanded {
				nodes = append(nodes, Node{ID: "item", Parent: "bar", Role: "text", Label: want, Bounds: bounds})
			} else {
				nodes = append(nodes, Node{ID: "expand", Parent: "bar", Role: "button", Label: "Expand notices", Actions: []string{"press"}, Bounds: bounds})
			}
			return Tree{Window: 1, Nodes: nodes}, nil
		case "act":
			if req.Params.ID == "expand" && req.Params.Action == "press" && !expanded {
				expanded = true
				return struct{}{}, nil
			}
		}
		return nil, fmt.Errorf("unexpected notice interaction: %s", req.Method)
	})
	got, err := businessWaitNotice(s, want)
	if err != nil || got.ID != "item" {
		t.Fatalf("wanted the actual notice inside the expanded bar, got %q, %v", got.ID, err)
	}
}

// The list moves after the row is found. The old center misses the
// button and a different row has the same rounded amount. Only the chosen
// button can open its breakdown. Exercise both native cost probes.
func TestRowCostFollowsTheChosenButtonAcrossListMotion(t *testing.T) {
	for _, kind := range []string{"request", "daily"} {
		t.Run(kind, func(t *testing.T) {
			stamp, model, amount := "2026-10-06 01:00:00", "claude-opus-5-5", "$0.0241"
			labels := []string{"Official channel reference price", "$0.024125"}
			if kind == "daily" {
				stamp, model, amount = "2026-10-06\nCCS daily total", "Claude Code · CCS", "$1.5"
				labels = []string{"Recorded daily cost", "$1.5", "All daily totals include a recorded cost.", "Only daily totals are available for this history"}
			}
			rect := Rect{X: 100, Y: 600, Width: 45, Height: 19}
			other := rect
			other.Y -= 46
			tree := Tree{Window: 1, Nodes: []Node{
				{ID: "table", Role: "table", Label: "Request details"},
				{ID: "other", Parent: "table", Role: "row", Bounds: other},
				{ID: "same", Parent: "other", Role: "button", Label: amount, Bounds: other, Actions: []string{"press"}},
				{ID: "chosen", Parent: "table", Role: "row", Bounds: rect},
				{ID: "date", Parent: "chosen", Role: "text", Label: stamp},
				{ID: "model", Parent: "chosen", Role: "text", Label: model},
				{ID: "cell", Parent: "chosen", Role: "cell"},
				{ID: "cost", Parent: "cell", Role: "button", Label: amount, Bounds: rect, Actions: []string{"press"}},
			}}
			open := false
			s := costTestSession(t, func(req costTestRequest) (any, error) {
				switch req.Method {
				case "windows":
					return map[string]any{"windows": []Window{{ID: 1, ContentBounds: Rect{Width: 1280, Height: 820}}}}, nil
				case "tree":
					if !open {
						return tree, nil
					}
					panel := Node{ID: "panel", Role: "popup", Label: "Row cost", Bounds: rect}
					out := Tree{Window: 1, Nodes: append(tree.Nodes, panel)}
					for i, text := range labels {
						out.Nodes = append(out.Nodes, Node{ID: fmt.Sprint(i), Parent: panel.ID, Role: "text", Label: text})
					}
					return out, nil
				case "act", "input":
					if !open {
						// Apply the final scroll delta between the tree reply and dispatch.
						button := &tree.Nodes[len(tree.Nodes)-1]
						button.Bounds.Y -= 22
						switch req.Method {
						case "act":
							open = req.Params.ID == button.ID && req.Params.Action == "press"
						case "input":
							if len(req.Params.Events) == 1 {
								ev, b := req.Params.Events[0], button.Bounds
								open = ev.Type == "click" && ev.X >= b.X && ev.X < b.X+b.Width && ev.Y >= b.Y && ev.Y < b.Y+b.Height
							}
						}
						if !open {
							return nil, fmt.Errorf("cost button moved to y=%g, missed with %s %+v", button.Bounds.Y, req.Method, req.Params)
						}
						return struct{}{}, nil
					}
					if len(req.Params.Events) == 1 && req.Params.Events[0].Key == "Escape" {
						open = false
						return struct{}{}, nil
					}
				}
				return nil, fmt.Errorf("unexpected request: %+v", req)
			})
			var got []string
			var err error
			if kind == "daily" {
				err = businessObserveCCSDaily(s, "2026-10-06")
				got, _ = s.Case.details["ccs_daily_cost"].([]string)
			} else {
				got, err = businessExactCost(s, businessPriceProbe{
					Name: "official-first", Model: model, Stamp: "2026-10-06T01:00", Contains: labels,
				})
			}
			if err != nil || !slices.Equal(got, labels) {
				t.Fatalf("cost breakdown %q, want %q, error %v", got, labels, err)
			}
		})
	}
}

func TestRowCostRejectsUnavailableButtonsInTheChosenRow(t *testing.T) {
	row := Node{ID: "chosen", Role: "row"}
	button := Node{ID: "outside", Parent: "other", Role: "button", Label: "$1.00", Actions: []string{"press"}, Bounds: Rect{Width: 45, Height: 19}}
	hidden, disabled, passive := button, button, button
	hidden.ID, hidden.Parent, hidden.States = "hidden", row.ID, []string{"offscreen"}
	disabled.ID, disabled.Parent, disabled.States = "disabled", row.ID, []string{"disabled"}
	passive.ID, passive.Parent, passive.Actions = "passive", row.ID, nil
	s := costTestSession(t, func(req costTestRequest) (any, error) {
		if req.Method != "tree" {
			return nil, fmt.Errorf("unexpected method %q", req.Method)
		}
		return Tree{Window: 1, Nodes: []Node{row, button, hidden, disabled, passive}}, nil
	})
	got, err := businessButtonIn(s, row, func(n Node) bool { return n.Label == button.Label })
	if err == nil || !strings.Contains(err.Error(), "no matching interactive child") {
		t.Fatalf("expected unavailable buttons to be rejected, got %+v, error %v", got, err)
	}
}

type costTestRequest struct {
	ID     uint64
	Method string
	Params struct {
		ID, Action string
		Events     []InputEvent
	}
}

func costTestSession(t *testing.T, reply func(costTestRequest) (any, error)) *Session {
	t.Helper()
	path := filepath.Join(testutil.RecycledTempDir(t), "c.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	done := make(chan error, 1)
	handle := func(conn net.Conn) error {
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			return err
		}
		var req costTestRequest
		if err := json.NewDecoder(conn).Decode(&req); err != nil {
			return err
		}
		result, err := reply(req)
		if err != nil {
			return err
		}
		return json.NewEncoder(conn).Encode(map[string]any{"id": req.ID, "result": result})
	}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				done <- err
				return
			}
			if err := handle(conn); err != nil {
				done <- err
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		if err := <-done; err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	})
	c := &Case{Ctx: t.Context(), details: map[string]any{}}
	return &Session{Case: c, Client: NewClient(path, 2*time.Second), Window: 1}
}

func TestPricingFixtureUsesExactBoundaryAndScheduleRates(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data := filepath.Join(root, "tokenscope")
	if err := writePricingFixture(root); err != nil {
		t.Fatal(err)
	}
	if err := writeBusinessFixtureFile(filepath.Join(data, "pricing.toml"), []byte(businessPricingRules)); err != nil {
		t.Fatal(err)
	}
	stamp := "2026-12-05T12:00:00+08:00[Asia/Shanghai]"
	if _, err := modelsdev.SyncWithBody(filepath.Join(data, "pricing-modelsdev.json"), []byte(businessModelsBody), stamp); err != nil {
		t.Fatal(err)
	}
	if _, err := openrouter.SyncWithBody(filepath.Join(data, "pricing-openrouter.json"), []byte(businessRouterBody), stamp); err != nil {
		t.Fatal(err)
	}
	dc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	service := report.NewService(report.ServiceConfig{})
	defer service.Close()
	handle, err := service.QueryBegin(t.Context(), report.SummaryOptions{DataDir: data, AcceptanceRoot: root,
		Discovery: &dc, By: aggregate.ByModel, AsOf: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}, true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := service.QueryEvents(t.Context(), handle.QueryID, query.EventFilter{})
	if err != nil || rows.Total != 19 {
		t.Fatalf("fixture event count: %d, %v", rows.Total, err)
	}
	want := map[string]string{"msg-acceptance-1": "0.024125", "msg-pricing-fallback": "0.0738", "msg-acceptance-5": "1.0884", "msg-acceptance-6": "2.176608",
		"msg-pricing-schedule-0": "0.015535", "msg-pricing-schedule-1": "0.003035"}
	for _, row := range rows.Rows {
		exact, ok := want[row.RecordID]
		if !ok {
			continue
		}
		if row.CostUSD == nil || row.CostUSD.String() != exact {
			t.Errorf("%s amount: want %s, got %v; breakdown: %+v", row.RecordID, exact, row.CostUSD, row.CostBreakdown)
		}
		d := row.CostBreakdown
		if d == nil || d.Matched == nil {
			t.Fatalf("%s missing pricing basis: %+v", row.RecordID, row)
		}
		switch row.RecordID {
		case "msg-acceptance-1":
			if !d.Matched.Official || d.Matched.RawKey != "anthropic/claude-opus-5.5" || d.Matched.CandidateCount != 1 ||
				d.Complete || !d.CacheWriteSplitEstimated || d.ExcludedCandidateWarning != nil {
				t.Errorf("official candidate lost priority or missing-tier disclosure: %+v / %+v", d, d.Matched)
			}
		case "msg-pricing-fallback":
			if d.Matched.Official || d.Matched.RawKey != "external/highest-fallback-probe" || d.Matched.CandidateCount != 4 ||
				d.Matched.Reason != "highest_complete_cost" || d.Matched.CompleteCandidateCount != 3 || d.Matched.IncompleteCandidatesExcluded != 1 ||
				!d.Complete || d.ExcludedCandidateWarning == nil || !strings.Contains(*d.ExcludedCandidateWarning, "incomplete/highest-fallback-probe") {
				t.Errorf("nonofficial fallback no longer checks whole complete candidates: %+v / %+v", d, d.Matched)
			}
			var found bool
			for _, line := range d.Lines {
				if line.Kind == pricing.CostCacheRead {
					found = line.RateKind == pricing.RateSameAsInput && line.UnitPrice != nil && line.UnitPrice.String() == "12" && line.Subtotal.String() == "0.036"
				}
			}
			if !found {
				t.Errorf("fallback lost same-as-input evidence: %+v", d.Lines)
			}
		}
		delete(want, row.RecordID)
	}
	if len(want) != 0 {
		t.Fatalf("missing pricing fixture events: %v", want)
	}
}

func TestPricingFixturePartialThenCompleteServeIndependentLoopbackSources(t *testing.T) {
	server := newBusinessPricingFixture()
	defer server.server.Close()
	server.failOpenRouter.Store(true)
	client := server.server.Client()
	for i, item := range []struct {
		path string
		code int
	}{
		{"/modelsdev/api.json", http.StatusOK},
		{"/openrouter/api/v1/models", http.StatusServiceUnavailable},
		{"/openrouter/api/v1/models", http.StatusOK},
	} {
		if i == 2 {
			server.failOpenRouter.Store(false)
		}
		res, err := client.Get(server.server.URL + item.path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != item.code {
			t.Errorf("%s: status %d want %d", item.path, res.StatusCode, item.code)
		}
	}
	if server.modelsHits.Load() != 1 || server.routerHits.Load() != 2 || server.unexpectedHits.Load() != 0 {
		t.Fatal("loopback sources did not retain independent request counters")
	}
}

func TestCacheTiersFixtureMaterializesDistinctExactCosts(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data := filepath.Join(root, "tokenscope")
	if err := writeCacheTiersFixture(root, data); err != nil {
		t.Fatal(err)
	}
	service := report.NewService(report.ServiceConfig{})
	defer service.Close()
	dc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	handle, err := service.QueryBegin(t.Context(), report.SummaryOptions{
		DataDir: data, AcceptanceRoot: root, Discovery: &dc, By: aggregate.ByModel,
		AsOf: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := service.QueryEvents(t.Context(), handle.QueryID, query.EventFilter{})
	if err != nil || rows.Total != 2 {
		t.Fatalf("real parsed fixture rows: %+v, %v", rows, err)
	}
	val := make(map[string]string)
	for _, row := range rows.Rows {
		if row.RecordID == "" || row.CostUSD == nil || row.CacheWrite.String() != "2000000" {
			t.Fatalf("missing ID, cost or total: %+v", row)
		}
		val[row.RecordID] = row.CostUSD.String()
	}
	if val["m-tiers-known"] != "9.7695" || val["m-tiers-unknown"] != "7.5195" {
		t.Errorf("tier totals: %+v", val)
	}
}
