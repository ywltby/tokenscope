package views

import (
	"fmt"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func TestAggregationNumericSort(t *testing.T) {
	const large = 1 << 60
	n := bigint.FromUint64
	groups := []aggregate.Group{
		{Requests: large + 1, Tokens: model.BigTokenCounts{Input: n(100), Output: n(large), CacheWrite: n(2), CacheRead: n(9)}},
		{Requests: large, Tokens: model.BigTokenCounts{Input: n(99), Output: n(large + 1), CacheWrite: n(4), CacheRead: n(8)}},
		{Requests: 1, Tokens: model.BigTokenCounts{Input: n(90), Output: n(3), CacheWrite: n(1), CacheRead: n(21)}},
	}
	var s aggregationSort
	rows := func() []int { return s.rows(groups, aggregate.ByDay, "1", "en", locales.In("en")) }
	rows()
	for _, tc := range []struct {
		col       int
		desc, asc []int
	}{
		{groupInputColumn, []int{2, 0, 1}, []int{0, 1, 2}}, // 111, 111, 112
		{groupOutputColumn, []int{1, 0, 2}, []int{2, 0, 1}},
		{groupWriteColumn, []int{1, 0, 2}, []int{2, 0, 1}},
		{groupReadColumn, []int{2, 0, 1}, []int{1, 0, 2}},
		{groupRequestsColumn, []int{0, 1, 2}, []int{2, 1, 0}},
	} {
		for _, want := range [][]int{tc.desc, tc.asc} {
			s.toggle(tc.col)
			if got := rows(); !slices.Equal(got, want) {
				t.Errorf("column %d descending=%v got %v, want %v", tc.col, s.descending, got, want)
			}
		}
	}
	amount := func(v string) *decimal.Decimal {
		d, err := decimal.ParseInput(v)
		if err != nil {
			t.Fatal(err)
		}
		return &d
	}
	groups = []aggregate.Group{
		{UnknownPricing: true},
		{TotalCostUSD: amount("1.000000001"), CostPartiallyUnknown: true},
		{HasEstimatedCost: true, CostUSD: *amount("1.000000002")},
		{TotalCostUSD: amount("0")},
		{UnknownPricing: true},
	}
	for _, want := range [][]int{{2, 1, 3, 0, 4}, {3, 1, 2, 0, 4}} {
		s.toggle(groupCostColumn)
		if got := rows(); !slices.Equal(got, want) {
			t.Errorf("costs descending=%v got %v, want %v", s.descending, got, want)
		}
	}
}

func TestAggregationSortByDisplayName(t *testing.T) {
	var s aggregationSort
	check := func(groups []aggregate.Group, by aggregate.GroupBy, lang string, want ...int) {
		t.Helper()
		got := s.rows(groups, by, "query", lang, locales.In(lang))
		if !slices.Equal(got, want) {
			t.Fatalf("%s %s: got %v, want %v", by, lang, got, want)
		}
		if cached := s.rows(groups, by, "query", lang, locales.In(lang)); &cached[0] != &got[0] {
			t.Fatal("unchanged snapshot sorted again")
		}
	}
	models := []aggregate.Group{{Key: modelid.MissingKey}, {Key: "Zeta"}, {Key: "zETA"}}
	check(models, aggregate.ByModel, "en", 0, 1, 2)
	check(models, aggregate.ByModel, "zh-Hans", 1, 2, 0)
	s.toggle(groupRequestsColumn)
	s.toggle(groupNameColumn)
	check(models, aggregate.ByModel, "zh-Hans", 1, 2, 0)
	s.toggle(groupNameColumn)
	check(models, aggregate.ByModel, "zh-Hans", 0, 1, 2)
	a, b := "a", "b"
	check([]aggregate.Group{{Key: "C:/b", Label: &b}, {Key: "D:/a", Label: &a}}, aggregate.ByProject, "en", 1, 0)
	check([]aggregate.Group{{Key: string(model.MiMo)}, {Key: string(model.WorkBuddy)}}, aggregate.ByAgent, "en", 1, 0)
	check([]aggregate.Group{{Key: "2026-12-20"}, {Key: "2026-01-02"}}, aggregate.ByDay, "en", 1, 0)
}

func TestAggregationSortAllBatches(t *testing.T) {
	var v DashboardView
	groups := make([]aggregate.Group, 250)
	for i := range groups {
		groups[i] = aggregate.Group{Key: fmt.Sprintf("model-%03d", i), Requests: uint64(i)}
	}
	amount := decimal.FromUint64(17)
	groups[249].TotalCostUSD = &amount
	d := controller.Dashboard{Summary: report.SummaryReport{By: aggregate.ByModel, Groups: groups}}
	m := locales.In("en")
	tt := newViewTester(func(c *ui.Context) {
		v.aggregation(c, theme.Palette(false), m, "en", false, d, &Business{}, 620)
	}, 980, 620)
	tt.Frame()
	header, _ := tt.AccessByRole(ui.RoleColumnHeader, m.Requests())
	tt.Scroll(300, 170, 0, 1500)
	tt.Frame()
	if row, ok := tt.AccessByRole(ui.RoleRow, "model-000"); ok && !row.Offscreen {
		t.Fatal("test must scroll away from the first row")
	}
	// Click the header padding, outside the selectable label.
	r := header.Bounds
	tt.ClickAt(r.X+3, r.Y+r.H/2)
	tt.Frame()
	top := tableTextBounds(t, tt, m.Aggregation(), "model-249")
	if top.Y < r.Y+r.H || top.Y > r.Y+r.H+40 {
		t.Fatalf("sort did not return to the first row: %v below %v", top, r)
	}
	cost := tableTextBounds(t, tt, m.Aggregation(), "$17.00")
	tt.ClickAt(cost.X+cost.W/2, cost.Y+cost.H/2)
	tt.Frame()
	present(t, tt, "Row cost")
	present(t, tt, "$17.0000")
}

func TestAggregationSortHeaders(t *testing.T) {
	for _, tc := range []struct {
		lang  string
		width int
		dark  bool
	}{
		{"en", 980, false}, {"zh-Hans", 980, true},
		{"en", 1280, true}, {"zh-Hans", 1280, false},
	} {
		lang := tc.lang
		t.Run(fmt.Sprintf("%s-%d", lang, tc.width), func(t *testing.T) {
			m := locales.In(lang)
			var v DashboardView
			b := &Business{}
			changes := 0
			b.OnQueryChange = func(report.SummaryOptions) { changes++ }
			gpt, glm := "GPT", "glm"
			d := controller.Dashboard{Summary: report.SummaryReport{By: aggregate.ByModel, Groups: []aggregate.Group{
				{Key: "a", Label: &gpt, Requests: 10},
				{Key: "Beta", Requests: 2},
				{Key: "Zeta", Requests: 5},
				{Key: "channel/glm", Label: &glm, Requests: 7},
			}}}
			tt := ui.NewTesterWith(func(c *ui.Context) {
				v.aggregation(c, theme.Palette(tc.dark), m, lang, tc.dark, d, b, 620)
			}, tc.width, 620, interactionTesterOptions(tc.dark))
			tt.SetLocale(lang)
			tt.Frame()
			bounds := func(text string) ui.Rect { return tableTextBounds(t, tt, m.Aggregation(), text) }
			press := func(text string) {
				r := bounds(text)
				tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
				tt.Frame()
			}
			check := func(col string, dir ui.SortDirection, names ...string) {
				t.Helper()
				n, ok := tt.AccessByRole(ui.RoleColumnHeader, col)
				if !ok || n.Sort != dir || !n.Focusable {
					t.Fatalf("header %q missing or not sortable: %+v", col, n)
				}
				arrow := "↑"
				if dir == ui.SortDescending {
					arrow = "↓"
				}
				label := bounds(col)
				if r, ok := tt.Find(arrow); !ok || r.X < label.X+label.W || r.X+r.W > n.Bounds.X+n.Bounds.W {
					t.Fatalf("arrow %q at %v does not fit beside %q in %v", arrow, r, col, n.Bounds)
				}
				y := n.Bounds.Y
				for _, name := range append(names, m.AggregateTotal()) {
					r := bounds(name)
					if r.Y <= y {
						t.Fatalf("expected order %v before total, %q at %v after %v", names, name, r.Y, y)
					}
					y = r.Y
				}
			}
			check(m.Model(), ui.SortAscending, "Beta", glm, gpt, "Zeta")
			dragCopyTableText(t, tt, m.Aggregation(), m.Model())
			check(m.Model(), ui.SortAscending, "Beta", glm, gpt, "Zeta")
			press(m.Model())
			check(m.Model(), ui.SortDescending, "Zeta", gpt, glm, "Beta")
			for _, col := range []string{m.Input(), m.Output(), m.CacheWrite(), m.CacheRead(), m.Cost()} {
				press(col)
				check(col, ui.SortDescending, gpt, "Beta", "Zeta", glm)
			}
			// Keep the pointer in place as the direction arrow appears.
			requests, _ := tt.AccessByRole(ui.RoleColumnHeader, m.Requests())
			r := requests.Bounds
			clickRequests := func() {
				tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
				tt.Frame()
			}
			clickRequests()
			check(m.Requests(), ui.SortDescending, gpt, glm, "Zeta", "Beta")
			clickRequests()
			check(m.Requests(), ui.SortAscending, "Beta", "Zeta", glm, gpt)
			clickRequests()
			check(m.Requests(), ui.SortDescending, gpt, glm, "Zeta", "Beta")
			tt.Key(0, ui.KeyEnter)
			tt.Frame()
			check(m.Requests(), ui.SortAscending, "Beta", "Zeta", glm, gpt)
			tt.Key(0, ui.KeySpace)
			tt.Frame()
			check(m.Requests(), ui.SortDescending, gpt, glm, "Zeta", "Beta")
			d.Query.QueryID = "refreshed"
			d.Summary.Groups = append([]aggregate.Group(nil), d.Summary.Groups...)
			d.Summary.Groups[3].Requests = 100
			tt.Frame()
			check(m.Requests(), ui.SortDescending, glm, gpt, "Zeta", "Beta")
			dragCopyTableText(t, tt, m.Aggregation(), glm)
			if changes != 0 || d.Summary.Groups[0].Key != "a" {
				t.Fatal("sorting or copying changed the query or its snapshot")
			}
			press(glm)
			if changes != 1 || v.spec.Events.Model == nil || *v.spec.Events.Model != "channel/glm" {
				t.Fatalf("sorted drilldown lost the raw model key: %+v", v.spec.Events)
			}
		})
	}
}
