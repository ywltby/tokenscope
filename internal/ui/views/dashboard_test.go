package views

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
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
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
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

type pausedStartup struct {
	*usageFixture
	resume chan struct{}
}

func (f *pausedStartup) QueryBegin(ctx context.Context, o report.SummaryOptions, collect bool) (query.QueryHandle, error) {
	select {
	case <-f.resume:
		return f.usageFixture.QueryBegin(ctx, o, collect)
	case <-ctx.Done():
		return query.QueryHandle{}, ctx.Err()
	}
}

func TestDashboardStartupPreviewOnlyShowsHero(t *testing.T) {
	b, f := testUsage(t)
	backend := &pausedStartup{f, make(chan struct{})}
	b.Dashboard = controller.New(controller.Deps{Query: backend, Initial: b.Initial})
	defer b.Dashboard.Close()
	done := b.Dashboard.Refresh(controller.RefreshStartup)
	g := f.r.Totals
	g.Requests = 9876
	b.Dashboard.ShowPreview(g)
	v := readyRoot(t, b)
	tt := ui.NewTesterWith(v.Render, 980, 620, interactionTesterOptions(false))
	tt.SetLocale("en")
	present(t, tt, "9,876")
	present(t, tt, "Previous totals · Updating…")
	absent(t, tt, "Confirmed model")
	absent(t, tt, "raw/model")
	close(backend.resume)
	<-done
	tt.Frame()
	absent(t, tt, "9,876")
	absent(t, tt, "Previous totals · Updating…")
	present(t, tt, "Confirmed model")
}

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
	b, f := testUsage(t)
	cost, err := decimal.ParseInput("36904.05543584144")
	if err != nil {
		t.Fatal(err)
	}
	f.r.Totals.CostUSD, f.r.Totals.TotalCostUSD = cost, &cost
	f.r.Totals.Requests = 289332
	f.r.Totals.Tokens.CacheRead = bigint.FromUint64(62365205816)
	<-b.Dashboard.Refresh(controller.RefreshManual)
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
		for _, app := range []string{"Claude Code", "Codex", "WorkBuddy", "WorkBuddy AI", "Antigravity CLI", "Antigravity IDE 1.16.5", "CodeBuddy CLI", "ZCode", "DeepSeek Harness", "Xiaomi MiMo", "Qoder", "Qoder CN"} {
			n, ok := tt.AccessByRole(ui.RoleRadio, app)
			if !ok || n.Description != app || n.Bounds.Y != first.Bounds.Y || n.Bounds.H != 32 || n.Bounds.W != 32 || n.Bounds.X+n.Bounds.W > float32(tc.w) {
				t.Fatalf("expected a 32×32 icon with tooltip %q in the filter row: %+v", app, n)
			}
			if label, ok := tt.AccessByRole(ui.RoleText, app); ok && label.Bounds.Y >= first.Bounds.Y && label.Bounds.Y < first.Bounds.Y+first.Bounds.H {
				t.Fatalf("app name %s is visibly rendered", app)
			}
		}
		amount := present(t, tt, "$36,904.06")
		tokens := present(t, tt, "62,365,205,942")
		requests := present(t, tt, "289,332")
		if amount.H > 65 || tokens.H > 42 || amount.X+amount.W > tokens.X || tokens.X+tokens.W > requests.X {
			t.Errorf("grouped metrics wrap or overlap at width %d: %+v %+v %+v", tc.w, amount, tokens, requests)
		}
		click(t, tt, "$36,904.06")
		present(t, tt, tc.scope)
		present(t, tt, "$36,904.0554")
		absent(t, tt, "$36,904.05543584144")
		absent(t, tt, "†")
	}
}

func TestQoderDetailTimeMatchesOtherApps(t *testing.T) {
	const timestamp = "2026-12-26 12:34:56"
	for _, lang := range []string{"zh-Hans", "en"} {
		m := locales.In(lang)
		var d controller.Dashboard
		d.Query.QueryID = "time"
		d.Events.Total = 1
		d.Events.Rows = []query.EventRow{{RowID: "test", TS: timestamp, Agent: model.Codex, Model: "auto", Project: "demo"}}
		var v DashboardView
		tt := newViewTester(func(c *ui.Context) {
			v.details(c, theme.Palette(false), m, lang, false, d, &Business{}, 620)
		}, 1280, 620)
		tt.SetLocale(lang)
		tt.Frame()
		standard := tableTextBounds(t, tt, m.Detail(), timestamp)
		for _, agent := range []model.AgentKind{model.Qoder, model.QoderCN} {
			row := &d.Events.Rows[0]
			row.Agent, row.ObservedRequests = agent, 1
			tt.Frame()
			r := tableTextBounds(t, tt, m.Detail(), timestamp)
			if r != standard {
				t.Fatalf("%s timestamp bounds %v, want %v", agent, r, standard)
			}
			if _, ok := tt.AccessByRole(ui.RoleButton, timestamp); ok {
				t.Fatal("a request timestamp must be plain text")
			}
			dragCopyTableText(t, tt, m.Detail(), timestamp)
		}
	}
}

func TestDashboardDesktopIconsKeepTheirOwnColors(t *testing.T) {
	b, _ := testUsage(t)
	near := func(a, b uint8) bool { return math.Abs(float64(a)-float64(b)) <= 18 }
	for _, dark := range []bool{false, true} {
		tt := ui.NewTesterWith(readyRoot(t, b).Render, 980, 620, interactionTesterOptions(dark))
		tt.SetLocale("en")
		tt.Frame()
		img := tt.Image()
		for _, tc := range []struct {
			app    string
			dx, dy int
			want   ui.Color
		}{
			// Sample the interior of each mark and its background at 18 DIP.
			{"ZCode", -6, 0, ui.Hex("#0b0b0b")},
			{"ZCode", 0, 0, ui.Hex("#ffffff")},
			{"DeepSeek Harness", 0, -6, ui.Hex("#fafafa")},
			{"DeepSeek Harness", -3, -3, ui.Hex("#30343d")},
			{"Xiaomi MiMo", 0, 0, ui.Hex("#000000")},
			{"Xiaomi MiMo", 4, 3, ui.Hex("#fff2e4")},
			{"Xiaomi MiMo", -3, -3, ui.Hex("#fff2e4")},
			{"Qoder", -5, 0, ui.Hex("#ffffff")},
			{"Qoder", 3, -4, ui.Hex("#3f3e3d")},
			{"Qoder CN", -5, 0, ui.Hex("#ffffff")},
			{"Qoder CN", 3, -4, ui.Hex("#e5e5e5")},
		} {
			n, ok := tt.AccessByRole(ui.RoleRadio, tc.app)
			if !ok || n.Offscreen {
				t.Fatalf("%s filter not visible", tc.app)
			}
			center := n.Bounds.X + n.Bounds.W/2
			x, y := int(center)+tc.dx, int(n.Bounds.Y+n.Bounds.H/2)+tc.dy
			got := img.RGBAAt(x, y)
			if !near(got.R, tc.want.R) || !near(got.G, tc.want.G) || !near(got.B, tc.want.B) {
				t.Errorf("%s dark=%v offset=(%d,%d) got %v, want near %v", tc.app, dark, tc.dx, tc.dy, got, tc.want)
			}
		}
	}
}

type pagedUsageFixture struct {
	usageFixture
	collects []bool
}

func (f *pagedUsageFixture) QueryBegin(_ context.Context, _ report.SummaryOptions, collect bool) (query.QueryHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.collects = append(f.collects, collect)
	return query.QueryHandle{QueryID: strconv.Itoa(len(f.collects)), PricingRevision: "p1"}, nil
}

func (f *pagedUsageFixture) QuerySummary(_ context.Context, id string) (report.SummaryReport, error) {
	return report.SummaryReport{QueryID: id, PricingRevision: "p1"}, nil
}

func (f *pagedUsageFixture) checkQueries(t *testing.T, want ...bool) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.collects, want) {
		t.Fatalf("QueryBegin collect flags = %v, want %v", f.collects, want)
	}
}

func (f *pagedUsageFixture) QueryEvents(_ context.Context, id string, filter query.EventFilter) (query.EventList, error) {
	cursor := "first"
	if filter.Before != nil {
		cursor = "second"
	}
	row := query.EventRow{RowID: cursor, Cursor: cursor, Model: "test", Agent: model.Codex}
	return query.EventList{QueryID: id, PricingRevision: "p1", Rows: []query.EventRow{row}, Total: 2}, nil
}

func TestDashboardPagedRefreshHasOneAction(t *testing.T) {
	for _, tc := range []struct {
		locale, updated, refresh string
		clock                    bool
	}{
		{"zh-Hans", "已更新", "刷新", false},
		{"zh-Hans", "已更新", "刷新", true},
		{"en", "Updated", "Refresh", false},
		{"en", "Updated", "Refresh", true},
	} {
		t.Run(fmt.Sprintf("%s/clock=%t", tc.locale, tc.clock), func(t *testing.T) {
			f := &pagedUsageFixture{}
			c := controller.New(controller.Deps{Context: t.Context(), Query: f})
			defer c.Close()
			<-c.Refresh(controller.RefreshFilter)
			done := c.LoadMore()
			if done == nil {
				t.Fatal("could not load the second page")
			}
			<-done
			calls := 0
			b := &Business{Dashboard: c, OnManualRefresh: func() { calls++ }, Collection: func() collectionstatus.Status {
				return collectionstatus.Status{Phase: collectionstatus.Succeeded}
			}}
			tt := newViewTester(readyRoot(t, b).Render, 980, 620)
			tt.SetLocale(tc.locale)
			tt.Frame()
			if tc.clock {
				done = c.NotifyClockAdvanced()
			} else {
				done = c.NotifyUsageUpdated(1)
			}
			if done == nil {
				t.Fatal("notification did not start a refresh")
			}
			<-done
			tt.Frame()
			actions := 0
			for _, n := range tt.AccessAll() {
				if n.Role == ui.RoleButton && strings.Contains(n.Name, tc.refresh) {
					actions++
				}
			}
			if actions != 1 {
				t.Fatalf("got %d refresh buttons, want one", actions)
			}
			status, ok := tt.AccessByRole(ui.RoleStatus, tc.updated)
			if !ok || status.Offscreen || status.Focusable {
				t.Fatalf("missing non-interactive status %q", tc.updated)
			}
			tt.ClickAt(status.Bounds.X+status.Bounds.W/2, status.Bounds.Y+status.Bounds.H/2)
			if s := c.Snapshot(); calls != 0 || s.Query.QueryID != "2" || s.Summary.QueryID != "2" || s.Events.QueryID != "2" || len(s.Events.Rows) != 2 {
				t.Fatal("automatic refresh must replace the whole dashboard at the same depth")
			}
			f.checkQueries(t, false, false)
			click(t, tt, tc.refresh)
			eventuallyFrame(t, tt, func() bool { return !c.Snapshot().Busy })
			f.checkQueries(t, false, false, true)
			s := c.Snapshot()
			if calls != 1 || s.Query.QueryID != "3" || s.Summary.QueryID != "3" ||
				s.Events.QueryID != "3" || len(s.Events.Rows) != 1 || s.Events.Rows[0].Cursor != "first" {
				t.Fatal("manual refresh should publish one new summary and first page")
			}
		})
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

func TestDashboardCyclesAllAppFilters(t *testing.T) {
	b, _ := testUsage(t)
	var options report.SummaryOptions
	b.OnQueryChange = func(current report.SummaryOptions) { options = current }
	tt := newViewTester(readyRoot(t, b).Render, 980, 620)
	tt.SetLocale("en")
	for i, app := range []struct {
		name  string
		agent model.AgentKind
	}{
		{"Claude Code", model.ClaudeCode},
		{"Codex", model.Codex},
		{"WorkBuddy", model.WorkBuddy},
		{"WorkBuddy AI", model.WorkBuddyAI},
		{"Antigravity CLI", model.AntigravityCLI},
		{"Antigravity IDE 1.16.5", model.AntigravityIDE},
		{"CodeBuddy CLI", model.CodeBuddyCLI},
		{"ZCode", model.ZCode},
		{"DeepSeek Harness", model.DeepSeekHarness},
		{"Xiaomi MiMo", model.MiMo},
		{"Qoder", model.Qoder},
		{"Qoder CN", model.QoderCN},
	} {
		if i == 0 {
			click(t, tt, app.name)
		} else {
			tt.Key(0, ui.KeyRight)
		}
		node, ok := tt.AccessByRole(ui.RoleRadio, app.name)
		if !ok || !node.Checked || !node.Focused || options.Agent == nil || *options.Agent != app.agent {
			t.Fatalf("%s selected wrong filter: checked=%t focused=%t agent=%v", app.name, node.Checked, node.Focused, options.Agent)
		}
	}
	click(t, tt, "All apps")
	if node, ok := tt.AccessByRole(ui.RoleRadio, "All apps"); !ok || !node.Checked || options.Agent != nil {
		t.Fatalf("did not clear app filter: checked=%t agent=%v", node.Checked, options.Agent)
	}
}

func TestCodeBuddyFilterWithKeyboard(t *testing.T) {
	b, _ := testUsage(t)
	var options report.SummaryOptions
	b.OnQueryChange = func(current report.SummaryOptions) { options = current }
	tt := newViewTester(readyRoot(t, b).Render, 980, 620)
	tt.SetLocale("en")
	click(t, tt, "Antigravity IDE 1.16.5")
	tt.Key(0, ui.KeyRight)
	last, ok := tt.AccessByRole(ui.RoleRadio, "CodeBuddy CLI")
	if !ok || !last.Focused || !last.Checked || options.Agent == nil || *options.Agent != model.CodeBuddyCLI {
		t.Fatalf("keyboard did not select CodeBuddy: radio=%+v, agent=%v", last, options.Agent)
	}
}

func TestDashboardVisualAlignmentAndExactCounts(t *testing.T) {
	b, f := testUsage(t)
	f.r.Totals.Requests = 1234
	f.r.Totals.Tokens.Input = bigint.FromUint64(9007199254740993)
	f.r.Totals.Tokens.CacheWrite = bigint.BigUint{}
	<-b.Dashboard.Refresh(controller.RefreshManual)
	for _, size := range [][2]int{{980, 620}, {1280, 820}} {
		tt := newViewTester(readyRoot(t, b).Render, size[0], size[1])
		tt.SetLocale("en")
		brand := present(t, tt, "TokenScope")
		nav, ok := tt.AccessByRole(ui.RoleRadioGroup, "Main navigation")
		if !ok || math.Abs(float64(nav.Bounds.X-brand.X-brand.W-16)) > .5 ||
			math.Abs(float64(nav.Bounds.Y+nav.Bounds.H/2-brand.Y-brand.H/2)) > .5 {
			t.Errorf("navigation should sit beside the brand at width %d: brand %v, navigation %v", size[0], brand, nav.Bounds)
		}
		label := present(t, tt, "Cache hit rate")
		value := present(t, tt, "0.0%")
		if math.Abs(float64(label.X-value.X)) > 1 {
			t.Errorf("cache-hit label and value have different left edges: %v / %v", label, value)
		}
		present(t, tt, "9,007,199,254,741,077")
		requests := present(t, tt, "1,234")
		if math.Abs(float64(requests.Y+requests.H/2-value.Y-value.H/2)) > 1 {
			t.Errorf("cache-hit and request count have different vertical centers: %v / %v", value, requests)
		}
		present(t, tt, "Cache write 0 tokens")
		present(t, tt, "Output 42 tokens")
		heading, headingOK := tt.AccessByRole(ui.RoleHeading, "Usage by model")
		plot, ok := tt.AccessByRole(ui.RoleGroup, "Usage by model plot")
		if !headingOK || !ok || plot.Bounds.Y < heading.Bounds.Y+heading.Bounds.H {
			t.Errorf("plot should follow the chart title: %v / %v", heading.Bounds, plot.Bounds)
		}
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
