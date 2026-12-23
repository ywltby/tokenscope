package views

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func TestDashboardCostCoverage(t *testing.T) {
	for _, tc := range []struct {
		name, price     string
		output          int
		amount, display string
		unpriced        bool
	}{
		{"no-used-rate", "output=2", 0, "", "Unknown", true},
		{"no-match", "", 0, "", "Unknown", true},
		{"partial", "output=2", 3, "0.000006", "$0.000006", true},
		{"explicit-zero", "input=0", 0, "0", "$0.00", false},
		{"tiny", "input=0.001", 0, "7e-9", "$7.00e-9", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			src, data := filepath.Join(root, "claude"), filepath.Join(root, "data")
			for _, path := range []string{src, data} {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			line := fmt.Sprintf(`{"type":"assistant","sessionId":"sample","timestamp":"2026-07-17T15:02:00Z","message":{"model":"partial","id":"r","usage":{"input_tokens":7,"output_tokens":%d}}}`, tc.output)
			if err := os.WriteFile(filepath.Join(src, "attempt.jsonl"), []byte(line+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.price != "" {
				if err := os.WriteFile(filepath.Join(data, "pricing.toml"), []byte("[[model]]\nprefix='partial'\n"+tc.price+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			svc := report.NewService(report.ServiceConfig{})
			defer svc.Close()
			spec := controller.QuerySpec{Options: report.SummaryOptions{DataDir: data, AcceptanceRoot: root, SourcePlans: []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}}, By: aggregate.ByModel}}
			ctl := controller.New(controller.Deps{Context: t.Context(), Query: svc, Initial: spec})
			defer ctl.Close()
			<-ctl.Refresh(controller.RefreshManual)
			d := ctl.Snapshot()
			if len(d.Events.Rows) != 1 || len(d.Summary.DataGroups()) != 1 {
				t.Fatalf("rows=%d summary=%v events=%v warnings=%v", len(d.Events.Rows), d.SummaryError, d.EventsError, d.Summary.Warnings)
			}
			row := d.Events.Rows[0]
			m := locales.In("en")
			rangeCost, group, request := groupCost(d.Summary.Totals, m, "en"), groupCost(d.Summary.DataGroups()[0], m, "en"), eventCost(row, m, "en")
			if rangeCost.Amount != tc.amount || group.Amount != tc.amount || request.Amount != tc.amount || request.Partial != (tc.unpriced && tc.amount != "") {
				t.Errorf("want %q, scope=%q group=%q request=%+v", tc.amount, rangeCost.Amount, group.Amount, request)
			}
			for _, details := range [][]string{rangeCost.Details, group.Details, request.Details} {
				if slices.Contains(details, "Unpriced tokens: 7") != tc.unpriced {
					t.Errorf("missing or unexpected unpriced count: %v", details)
				}
			}
			if tc.unpriced && tc.price != "" && !slices.Contains(request.Details, m.UncachedInput()+" 7 · "+m.Unknown()) {
				t.Errorf("missing unpriced bucket: %v", request.Details)
			}
			if tc.amount != "" && (len(request.Formulas) != 1 || request.Formulas[0].Subtotal != tc.amount || request.Formulas[0].UnitPrice == "") {
				t.Errorf("formula missing: %v", request.Formulas)
			}
			tt := newViewTester(readyRoot(t, &Business{Dashboard: ctl, Initial: spec}).Render, 1280, 1460)
			tt.SetLocale("en")
			tt.Frame()
			var detail ui.Rect
			for _, dark := range []bool{true, false} {
				tt.SetDark(dark)
				tt.Frame()
				hero, group, footer, request := dashboardCostButtons(t, tt, tc.display)
				detail = request
				p := theme.Palette(dark)
				totalInk, rowInk := p.Text, p.Text
				if tc.amount == "" {
					totalInk = p.Warning
				}
				if tc.unpriced {
					rowInk = p.Warning
				}
				img := tt.Image()
				check := func(place string, r ui.Rect, ink ui.Color) {
					t.Helper()
					for y := int(r.Y); y < int(r.Y+r.H); y++ {
						for x := int(r.X); x < int(r.X+r.W); x++ {
							pixel := img.RGBAAt(x, y)
							if pixel.R == ink.R && pixel.G == ink.G && pixel.B == ink.B {
								return
							}
						}
					}
					t.Errorf("%s %s dark=%v: missing text color %v", place, tc.display, dark, ink)
				}
				check("range", hero, totalInk)
				check("total", footer, totalInk)
				check("group", group, rowInk)
				check("request", request, rowInk)
			}
			tt.ClickAt(detail.X+detail.W/2, detail.Y+detail.H/2)
			present(t, tt, "Row cost")
			if tc.unpriced {
				present(t, tt, "Unpriced tokens: 7")
			}
			if tc.amount == "0" && !strings.Contains(strings.Join(tt.Texts(), " "), "7 × $0.00 / M = $0.0000") {
				t.Errorf("explicit zero basis missing: %v", tt.Texts())
			}
		})
	}
}

func TestMixedCostExplainsCacheWriteInOneLine(t *testing.T) {
	recorded, estimated, total := decimal.FromUint64(1), decimal.FromUint64(2), decimal.FromUint64(3)
	g := aggregate.Group{CostDetail: "mixed", HasEstimatedCost: true, SourceCostUSD: &recorded, CostUSD: estimated, TotalCostUSD: &total,
		SourceCostState: "full", CacheWriteSplitEstimated: true}
	for _, tc := range []struct{ lang, recorded, note string }{
		{"zh-Hans", "日汇总费用（全部已记录）", "缓存写入缺少分档数据，按总写入量估算。"},
		{"en", "Daily cost (fully recorded)", "Cache write tiers unavailable. Estimated from total writes."},
	} {
		m := locales.In(tc.lang)
		got := groupCost(g, m, tc.lang)
		if len(got.Parts) != 2 || got.Parts[0].Label != m.RequestEstimate() || got.Parts[1].Label != tc.recorded ||
			!slices.Equal(got.Details, []string{tc.note}) {
			t.Errorf("%s: unexpected cost breakdown %+v", tc.lang, got)
		}
	}
}

func TestDashboardGroupAndDailyCostPreservePriceAssumptions(t *testing.T) {
	zero := decimal.FromUint64(0)
	for _, lang := range []string{"en", "zh-Hans"} {
		m := locales.In(lang)
		for _, assumed := range []bool{true, false} {
			g := aggregate.Group{HasEstimatedCost: true, TotalCostUSD: &zero, CachePriceZeroEstimated: assumed, CacheWriteSplitEstimated: assumed}
			row := query.EventRow{Rollup: &query.RollupRowMeta{Day: "2026-07-17", HasEstimatedCost: true, TotalCostUSD: &zero, CachePriceZeroEstimated: assumed, CacheWriteSplitEstimated: assumed}}
			for _, d := range [][]string{groupCost(g, m, lang).Details, eventCost(row, m, lang).Details} {
				if slices.Contains(d, m.CachePriceZeroEstimate()) != assumed || slices.Contains(d, m.CacheWriteTierEstimate()) != assumed {
					t.Errorf("estimate disclosure, locale=%s assumed=%v: %v", lang, assumed, d)
				}
			}
		}
	}
}

func TestDashboardDailyCostExplanations(t *testing.T) {
	usd := decimal.FromUint64(3)
	r := aggregate.RollupContribution{Day: "2026-07-17", SourceTZ: "UTC", Model: "daily", App: model.ClaudeCode, Source: "ccs", Requests: 1, Tokens: model.TokenCounts{Input: 19}, SourceCostUSD: &usd}
	e := model.UsageEvent{Agent: model.ClaudeCode, Model: "detail", InputTokens: 7, TS: time.Date(2026, 7, 17, 10, 0, 0, 0, time.UTC)}
	for _, tc := range []struct{ lang, full, partial, absent, daily, request string }{
		{"zh-Hans", "日汇总费用（全部已记录）", "日汇总费用（部分已记录）", "日汇总未提供来源费用。", "部分日汇总用量没有来源费用，也无法按费率估算。", "部分请求用量无法按单价估算费用。"},
		{"en", "Daily cost (fully recorded)", "Daily cost (partially recorded)", "The daily totals have no recorded cost.", "Some daily usage has no recorded cost and could not be priced.", "Some request usage could not be priced."},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			m := locales.In(tc.lang)
			reason := "rollup_only"
			// Missing source cost alone does not imply missing prices.
			for _, coverage := range []struct {
				state, explanation string
				unpriced           bool
			}{
				{"full", tc.full, false},
				{"partial", tc.partial, false},
				{"partial", tc.partial, true},
				{"absent", tc.absent, false},
				{"absent", tc.absent, true},
			} {
				state := coverage.state
				estimated := state != "full" && !coverage.unpriced
				g := aggregate.Group{SourceCostState: state, CostDetail: "rollup_only", HasEstimatedCost: estimated}
				day := &query.RollupRowMeta{Day: r.Day, SourceCostState: &state, CostDetail: "rollup_only", HasEstimatedCost: estimated}
				if state != "absent" {
					g.SourceCostUSD, day.SourceCostUSD = &usd, &usd
				}
				if coverage.unpriced {
					g.UnknownReason = reason
					day.UnknownReason = &reason
					g.UnknownTokens = g.UnknownTokens.AddCounts(r.Tokens)
					day.UnknownTokens = g.UnknownTokens
				}
				for _, pop := range []components.CostPopoverOptions{groupCost(g, m, tc.lang), eventCost(query.EventRow{Rollup: day}, m, tc.lang)} {
					details := pop.Details
					recorded := slices.Contains(pop.Parts, components.CostPart{Label: coverage.explanation, Amount: "3"})
					if recorded != (state != "absent") || slices.Contains(details, coverage.explanation) != (state == "absent") ||
						slices.Contains(details, tc.daily) != coverage.unpriced ||
						slices.Contains(details, state) || slices.Contains(details, reason) || slices.Contains(details, tc.request) {
						t.Errorf("%s details: %v", state, details)
					}
				}
			}
			// Both contributions may independently be missing a rate. Keep
			// the two explanations separate, including the aggregate footer.
			unknownDaily := r
			unknownDaily.SourceCostUSD = nil
			for _, by := range []aggregate.GroupBy{aggregate.ByDay, aggregate.ByModel} {
				mixed, err := aggregate.AggregateWithRollups([]model.UsageEvent{e}, []aggregate.RollupContribution{unknownDaily}, by, time.UTC, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, g := range append([]aggregate.Group{mixed.Totals}, mixed.Groups...) {
					d := groupCost(g, m, tc.lang).Details
					if slices.Contains(d, tc.request) != (g.CostDetail != "rollup_only") || slices.Contains(d, tc.daily) != (g.CostDetail != "") ||
						slices.Contains(d, "mixed") || slices.Contains(d, "rollup_only") {
						t.Errorf("%s mixed reasons for %s: %v", by, g.Key, d)
					}
				}
				a, err := aggregate.AggregateWithRollups([]model.UsageEvent{e}, []aggregate.RollupContribution{r}, by, time.UTC, nil)
				if err != nil {
					t.Fatal(err)
				}
				full := "full"
				row := query.EventRow{RowID: "daily", Agent: r.App, Model: r.Model, Rollup: &query.RollupRowMeta{
					Day: r.Day, Source: r.Source, TotalCostUSD: &usd, SourceCostUSD: &usd, SourceCostState: &full, CostDetail: "rollup_only"}}
				tt, _ := renderDashboardReport(t, a, []query.EventRow{row})
				tt.SetLocale(tc.lang)
				tt.Frame()
				var scope ui.Rect
				for _, n := range tt.AccessAll() {
					if n.Role == ui.RoleButton && !n.Offscreen && n.Name == "$3.00" && (scope.W == 0 || n.Bounds.Y < scope.Y) {
						scope = n.Bounds
					}
				}
				if scope.W == 0 {
					t.Fatalf("%s: missing scope cost button: %v", by, tt.Texts())
				}
				tt.ClickAt(scope.X+scope.W/2, scope.Y+scope.H/2)
				tt.Frame()
				if !tt.HasText(tc.full) || !tt.HasText(tc.request) || !tt.HasText(m.UnpricedTokens()+": 7") ||
					tt.HasText(tc.daily) || slices.Contains(tt.Texts(), "full") || tt.HasText(reason) {
					t.Errorf("%s scope cost incorrectly explained: %v", by, tt.Texts())
				}
			}
		})
	}
}

func TestDashboardZeroRequestDailyContribution(t *testing.T) {
	zero := decimal.FromUint64(0)
	r := aggregate.RollupContribution{Day: "2026-07-17", SourceTZ: "UTC", Model: "daily", App: model.ClaudeCode, Source: "ccs", Tokens: model.TokenCounts{Input: 7}, SourceCostUSD: &zero}
	a, err := aggregate.AggregateWithRollups(nil, []aggregate.RollupContribution{r}, aggregate.ByModel, time.UTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	row := query.EventRow{RowID: "daily", Agent: r.App, Model: r.Model, Input: a.Totals.Tokens.Input, Rollup: &query.RollupRowMeta{
		Day: r.Day, Source: r.Source, SourceCostUSD: &zero, TotalCostUSD: &zero, CostDetail: "rollup_only"}}
	tt, _ := renderDashboardReport(t, a, []query.EventRow{row})
	if a.Totals.Requests != 0 || tt.HasText("No usage in this range") {
		t.Fatalf("daily zero ledger amount: %v", tt.Texts())
	}
	btn, _, _, _ := dashboardCostButtons(t, tt, "$0.00")
	tt.ClickAt(btn.X+btn.W/2, btn.Y+btn.H/2)
	present(t, tt, "Current scope")
	present(t, tt, locales.In("en").DailyCostsFull())
}

// Costs are buttons. Check the range, data row, footer and request row
// separately so a matching amount in another panel cannot hide a regression.
func dashboardCostButtons(t *testing.T, tt *ui.Tester, want string) (hero, group, footer, detail ui.Rect) {
	t.Helper()
	agg, ok := tt.AccessByRole(ui.RoleTable, "Aggregation")
	grid, found := tt.AccessByRole(ui.RoleTable, "Request details")
	if !ok || !found {
		t.Fatal("missing aggregation or request table")
	}
	var groupButtons []ui.Rect
	for _, n := range tt.AccessAll() {
		if n.Role != ui.RoleButton || n.Name != want || n.Offscreen {
			continue
		}
		switch y := n.Bounds.Y; {
		case y < agg.Bounds.Y:
			hero = n.Bounds
		case y < agg.Bounds.Y+agg.Bounds.H:
			groupButtons = append(groupButtons, n.Bounds)
		case y >= grid.Bounds.Y && y < grid.Bounds.Y+grid.Bounds.H:
			detail = n.Bounds
		}
	}
	if hero.W == 0 || len(groupButtons) != 2 || detail.W == 0 {
		t.Fatalf("want %s in all four places, got range=%v, group buttons=%d, detail=%v: %v", want, hero, len(groupButtons), detail, tt.Texts())
	}
	group, footer = groupButtons[0], groupButtons[1]
	if group.Y > footer.Y {
		group, footer = footer, group
	}
	return hero, group, footer, detail
}
