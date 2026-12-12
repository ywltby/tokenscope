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
			_, detail := dashboardCostButtons(t, tt, tc.display)
			tt.ClickAt(detail.X+detail.W/2, detail.Y+detail.H/2)
			present(t, tt, "Row cost")
			if tc.unpriced {
				present(t, tt, "Unpriced tokens: 7")
			}
			if tc.amount == "0" && !strings.Contains(strings.Join(tt.Texts(), " "), "7 × $0.00 / M = $0.00") {
				t.Errorf("explicit zero basis missing: %v", tt.Texts())
			}
		})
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
	btn, _ := dashboardCostButtons(t, tt, "$0.00")
	tt.ClickAt(btn.X+btn.W/2, btn.Y+btn.H/2)
	present(t, tt, "Current scope")
	present(t, tt, locales.In("en").HistoricalCost())
}

// Costs are buttons. Check the range, data row, footer and request row
// separately so a matching amount in another panel cannot hide a regression.
func dashboardCostButtons(t *testing.T, tt *ui.Tester, want string) (hero, detail ui.Rect) {
	t.Helper()
	agg, ok := tt.AccessByRole(ui.RoleTable, "Aggregation")
	grid, found := tt.AccessByRole(ui.RoleTable, "Request details")
	if !ok || !found {
		t.Fatal("missing aggregation or request table")
	}
	groupCount := 0
	for _, n := range tt.AccessAll() {
		if n.Role != ui.RoleButton || n.Name != want || n.Offscreen {
			continue
		}
		switch y := n.Bounds.Y; {
		case y < agg.Bounds.Y:
			hero = n.Bounds
		case y < agg.Bounds.Y+agg.Bounds.H:
			groupCount++
		case y >= grid.Bounds.Y && y < grid.Bounds.Y+grid.Bounds.H:
			detail = n.Bounds
		}
	}
	if hero.W == 0 || groupCount != 2 || detail.W == 0 {
		t.Fatalf("want %s in all four places, got range=%v, group buttons=%d, detail=%v: %v", want, hero, groupCount, detail, tt.Texts())
	}
	return hero, detail
}
