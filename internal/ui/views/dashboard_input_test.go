package views

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
)

func renderDashboardReport(t *testing.T, a aggregate.Aggregated, events []query.EventRow) (*ui.Tester, *usageFixture) {
	t.Helper()
	f := &usageFixture{r: report.SummaryReport{QueryID: "frozen", PricingRevision: "p1", By: a.By, Groups: a.Groups, Totals: a.Totals}, events: events}
	spec := controller.QuerySpec{Options: report.SummaryOptions{By: a.By}}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f, Initial: spec})
	t.Cleanup(c.Close)
	<-c.Refresh(controller.RefreshFilter)
	tt := newViewTester(readyRoot(t, &Business{Dashboard: c, Initial: spec}).Render, 1280, 1460)
	tt.SetLocale("en")
	tt.Frame()
	return tt, f
}

// Read the accessible data cells within this specific table. The same
// number can appear in a hero, chart, footer and neighboring cache column.
func dashboardColumn(t *testing.T, tt *ui.Tester, table string, column int) []string {
	t.Helper()
	grid, ok := tt.AccessByRole(ui.RoleTable, table)
	if !ok {
		t.Fatalf("missing %s table: %v", table, tt.Texts())
	}
	var values []string
	nodes := tt.AccessAll()
	for _, n := range nodes {
		if n.Role == ui.RoleCell && n.ColumnIndex == column && !n.Offscreen && n.Bounds.Y >= grid.Bounds.Y &&
			n.Bounds.Y < grid.Bounds.Y+grid.Bounds.H {
			// MyGo exposes the text as the accessible child of the cell.
			for _, child := range nodes {
				x, y := child.Bounds.X+child.Bounds.W/2, child.Bounds.Y+child.Bounds.H/2
				if child.Role == ui.RoleText && !child.Offscreen && x >= n.Bounds.X && x < n.Bounds.X+n.Bounds.W &&
					y >= n.Bounds.Y && y < n.Bounds.Y+n.Bounds.H {
					values = append(values, child.Name)
				}
			}
		}
	}
	return values
}

func TestDashboardInputColumnMatchesRequestsAndDailyRollups(t *testing.T) {
	for _, tc := range []struct {
		name               string
		write, read        uint64
		prompt, total, hit string
	}{
		{"cached", 0, 1000, "1,200", "1240", "83.3%"},
		{"split-write", 60, 1000, "1,260", "1300", "79.4%"},
		{"uncached", 0, 0, "200", "240", "0.0%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := model.UsageEvent{Agent: model.ClaudeCode, Model: "sample", InputTokens: 200, OutputTokens: 40,
				CacheWriteTokens: tc.write, CacheReadTokens: tc.read, CacheWriteSplitKnown: true, CacheWrite5m: tc.write / 3, CacheWrite1h: tc.write - tc.write/3, TS: time.Unix(1234567, 0)}
			a, err := aggregate.Aggregate([]model.UsageEvent{e}, aggregate.ByModel, time.UTC, nil)
			if err != nil {
				t.Fatal(err)
			}
			b := e.TokenCounts().ToBig()
			request := query.EventRow{Agent: e.Agent, Model: e.Model, RowID: "request", Input: b.Input, Output: b.Output, CacheWrite: b.CacheWrite, CacheRead: b.CacheRead}
			day := request
			day.RowID = "day"
			day.Rollup = &query.RollupRowMeta{Day: "2026-10-13", Source: "ccs"}
			tt, _ := renderDashboardReport(t, a, []query.EventRow{request, day})
			aggregated, details := dashboardColumn(t, tt, "Aggregation", 2), dashboardColumn(t, tt, "Request details", 5)
			if !slices.Contains(aggregated, tc.prompt) || !slices.Equal(details, []string{tc.prompt, tc.prompt}) {
				t.Errorf("prompt=%s aggregate=%q request and daily=%q", tc.prompt, aggregated, details)
			}
			if got := dashboardColumn(t, tt, "Request details", 7); !slices.Equal(got, []string{b.CacheWrite.String(), b.CacheWrite.String()}) {
				t.Errorf("cache write subcolumn %v", got)
			}
			if a.Totals.Tokens.Total().String() != tc.total || request.Input.String() != "200" || !tt.HasText(tc.hit) {
				t.Errorf("original buckets, total or hit rate changed: %+v, %v", a.Totals.Tokens, tt.Texts())
			}
		})
	}
}

func TestDashboardInputColumnCopiesItsAccessibleValue(t *testing.T) {
	e := model.UsageEvent{Agent: model.ClaudeCode, Model: "sample", InputTokens: 200, OutputTokens: 40, CacheReadTokens: 1000, TS: time.Unix(1234567, 0)}
	a, err := aggregate.Aggregate([]model.UsageEvent{e}, aggregate.ByModel, time.UTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := e.TokenCounts().ToBig()
	request := query.EventRow{Agent: e.Agent, Model: e.Model, RowID: "request", Input: b.Input, Output: b.Output, CacheRead: b.CacheRead}
	tt, _ := renderDashboardReport(t, a, []query.EventRow{request})
	const want = "1,200"
	for _, table := range []string{"Aggregation", "Request details"} {
		grid, ok := tt.AccessByRole(ui.RoleTable, table)
		if !ok {
			t.Fatalf("missing %s", table)
		}
		copied := false
		for _, n := range tt.AccessAll() {
			if n.Role != ui.RoleText || n.Name != want || n.Offscreen ||
				n.Bounds.Y < grid.Bounds.Y || n.Bounds.Y >= grid.Bounds.Y+grid.Bounds.H {
				continue
			}
			tt.SetClipboard("no selection")
			for range 2 {
				tt.ClickAt(n.Bounds.X+n.Bounds.W/2, n.Bounds.Y+n.Bounds.H/2)
			}
			tt.Key(ui.Cmd, ui.KeyC)
			copied = tt.Clipboard() == want
			break
		}
		if !copied {
			t.Errorf("%s did not copy the displayed input %q, got %q", table, want, tt.Clipboard())
		}
	}
}

func TestDashboardInputColumnKeepsWideCounts(t *testing.T) {
	first := model.UsageEvent{Agent: model.ClaudeCode, Model: "wide", InputTokens: math.MaxUint64, TS: time.Unix(1, 0)}
	second := model.UsageEvent{Agent: model.ClaudeCode, Model: "wide", CacheReadTokens: 2, CacheWriteTokens: 1, TS: time.Unix(2, 0)}
	a, err := aggregate.Aggregate([]model.UsageEvent{first, second}, aggregate.ByModel, time.UTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := a.Totals.Tokens
	day := query.EventRow{RowID: "rollup", Agent: first.Agent, Model: first.Model, Input: b.Input, CacheRead: b.CacheRead, CacheWrite: b.CacheWrite, Rollup: &query.RollupRowMeta{Day: "2026-10-13", Source: "ccs"}}
	tt, _ := renderDashboardReport(t, a, []query.EventRow{day})
	const expected = "18,446,744,073,709,551,618"
	if got := dashboardColumn(t, tt, "Request details", 5); !slices.Equal(got, []string{expected}) {
		t.Errorf("wide rollup input=%v, want %s", got, expected)
	}
	if !slices.Contains(dashboardColumn(t, tt, "Aggregation", 2), expected) {
		t.Fatalf("wide group input missing: %v", tt.Texts())
	}
}
