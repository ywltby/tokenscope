package views

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
)

type usageFixture struct {
	mu     sync.Mutex
	filter query.EventFilter
	r      report.SummaryReport
	events []query.EventRow
}

func (f *usageFixture) QueryBegin(context.Context, report.SummaryOptions, bool) (query.QueryHandle, error) {
	return query.QueryHandle{QueryID: "frozen", PricingRevision: "p1"}, nil
}
func (f *usageFixture) QuerySummary(context.Context, string) (report.SummaryReport, error) {
	return f.r, nil
}
func (f *usageFixture) QueryEvents(_ context.Context, _ string, filter query.EventFilter) (query.EventList, error) {
	f.mu.Lock()
	f.filter = filter
	f.mu.Unlock()
	return query.EventList{QueryID: "frozen", PricingRevision: "p1", Rows: f.events, Total: uint64(len(f.events))}, nil
}
func (f *usageFixture) Release(string) bool { return true }

func testUsage(t *testing.T) (*Business, *usageFixture) {
	t.Helper()
	known, err := decimal.ParseInput("1.005000001")
	if err != nil {
		t.Fatal(err)
	}
	count := bigint.FromUint64(42)
	label, cover := "Confirmed model", "2026-12-03"
	g := aggregate.Group{Key: "stats-id", Label: &label, Requests: 3, Tokens: model.BigTokenCounts{Input: count, Output: count, CacheWrite: count, CacheRead: count},
		HasEstimatedCost: true, TotalCostUSD: &known, CostUSD: known, CostPartiallyUnknown: true, UnknownPricing: true}
	f := &usageFixture{r: report.SummaryReport{QueryID: "frozen", PricingRevision: "p1", By: aggregate.ByModel, Groups: []aggregate.Group{g}, Totals: g}, events: []query.EventRow{
		{Agent: model.Codex, Model: "raw/model", RowID: "request", TS: "2026-12-03", CoveredByRollup: &cover},
		{Agent: model.Codex, Model: "daily/model", RowID: "rollup", Rollup: &query.RollupRowMeta{Day: "2026-12-03", Source: "ccs", Requests: 2}},
	}}
	spec := controller.QuerySpec{Options: report.SummaryOptions{By: aggregate.ByModel}}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f, Initial: spec})
	t.Cleanup(c.Close)
	<-c.Refresh(controller.RefreshFilter)
	return &Business{Dashboard: c, Initial: spec}, f
}

func TestDashboardStructureAndCostAcrossViewports(t *testing.T) {
	b, _ := testUsage(t)
	for _, tc := range []struct {
		w, h                          int
		dark                          bool
		locale, heading, label, scope string
	}{
		{980, 620, false, "zh-Hans", "用量汇总", "全部应用", "当前范围费用"},
		{980, 620, true, "en", "Usage summary", "All apps", "Current scope"},
		{1280, 820, false, "en", "Usage summary", "All apps", "Current scope"},
		{1280, 820, true, "zh-Hans", "用量汇总", "全部应用", "当前范围费用"},
	} {
		v := readyRoot(t, b)
		tt := ui.NewTesterWith(v.Render, tc.w, tc.h, interactionTesterOptions(tc.dark))
		tt.SetLocale(tc.locale)
		present(t, tt, tc.heading)
		first, ok := tt.AccessByRole(ui.RoleRadio, tc.label)
		if !ok {
			t.Fatalf("no all-app icon: %v", tt.Texts())
		}
		for _, app := range []string{"Claude Code", "Codex", "WorkBuddy", "WorkBuddy AI", "Antigravity CLI", "CodeBuddy CLI", "ZCode"} {
			n, ok := tt.AccessByRole(ui.RoleRadio, app)
			if !ok || n.Bounds.Y != first.Bounds.Y || n.Bounds.W < 32 || n.Bounds.X+n.Bounds.W > float32(tc.w) {
				t.Fatalf("icon %q outside row: %+v", app, n)
			}
			if label, ok := tt.AccessByRole(ui.RoleText, app); ok && label.Bounds.Y >= first.Bounds.Y && label.Bounds.Y < first.Bounds.Y+first.Bounds.H {
				t.Fatalf("app name %s is visibly rendered", app)
			}
		}
		present(t, tt, "$1.01")
		click(t, tt, "$1.01")
		present(t, tt, tc.scope)
		present(t, tt, "$1.005000001")
		absent(t, tt, "†")
	}
}

func TestDashboardCollectionClockAndStickyNavigation(t *testing.T) {
	b, _ := testUsage(t)
	state := collectionstatus.Status{Phase: collectionstatus.Succeeded}
	b.Collection = func() collectionstatus.Status { return state }
	tt := newViewTester(readyRoot(t, b).Render, 980, 620)
	tt.SetLocale("en")
	present(t, tt, "Updated")
	state.Phase = collectionstatus.Running
	tt.Frame()
	present(t, tt, "Reading")
	state.Phase = collectionstatus.Succeeded
	tt.Advance(999 * time.Millisecond)
	present(t, tt, "Reading")
	tt.Advance(time.Millisecond)
	present(t, tt, "Updated")
	state.HasWarnings = true
	tt.Frame()
	present(t, tt, "Updated · partial issues")
	state.Phase = collectionstatus.Failed
	tt.Frame()
	present(t, tt, "Read failed")
	before := present(t, tt, "TokenScope")
	tt.Scroll(450, 550, 0, 510)
	if got := present(t, tt, "TokenScope"); got != before {
		t.Fatalf("navigation moved: %v -> %v", before, got)
	}
}

func TestCodeBuddyFilterWithKeyboard(t *testing.T) {
	b, _ := testUsage(t)
	var options report.SummaryOptions
	b.OnQueryChange = func(current report.SummaryOptions) { options = current }
	tt := newViewTester(readyRoot(t, b).Render, 980, 620)
	tt.SetLocale("en")
	click(t, tt, "Antigravity CLI")
	tt.Key(0, ui.KeyRight)
	last, ok := tt.AccessByRole(ui.RoleRadio, "CodeBuddy CLI")
	if !ok || !last.Focused || !last.Checked || options.Agent == nil || *options.Agent != model.CodeBuddyCLI {
		t.Fatalf("keyboard did not select CodeBuddy: radio=%+v, agent=%v", last, options.Agent)
	}
}

func TestDashboardModelDrillUsesStableKey(t *testing.T) {
	b, f := testUsage(t)
	tt := newViewTester(readyRoot(t, b).Render, 1280, 820)
	tt.SetLocale("en")
	r, ok := tt.AccessByRole(ui.RoleRow, "Confirmed model")
	for i := 0; (!ok || r.Bounds.Y >= 820) && i < 6; i++ {
		tt.Scroll(180, 735, 0, 335)
		r, ok = tt.AccessByRole(ui.RoleRow, "Confirmed model")
	}
	if !ok || r.Bounds.Y >= 820 {
		t.Fatalf("group row unavailable: %+v", r)
	}
	absent(t, tt, "›")
	tt.ClickAt(r.Bounds.X+35, r.Bounds.Y+r.Bounds.H/2)
	eventuallyFrame(t, tt, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.filter.Model != nil && *f.filter.Model == "stats-id"
	})
}
