package views

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
)

func TestDashboardEmptyRangeHasNoQuotedAmount(t *testing.T) {
	a, err := aggregate.Aggregate(nil, aggregate.ByModel, time.UTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	tt, _ := renderDashboardReport(t, a, nil)
	if tt.HasText("$0.00") || tt.HasText("Unknown") || !tt.HasText("—") || !tt.HasText("No usage in this range") {
		t.Fatalf("empty range has a price or no empty state: %v", tt.Texts())
	}
}

func TestDashboardUsesStructuralTotalOnly(t *testing.T) {
	for _, name := range []string{"", "test-model", "合计"} {
		t.Run("model-"+name, func(t *testing.T) {
			var events []model.UsageEvent
			if name != "" {
				events = []model.UsageEvent{{Agent: model.Codex, Model: name, InputTokens: 200, CacheReadTokens: 1000, OutputTokens: 40, TS: time.UnixMilli(1791900000000)}}
			}
			a, err := aggregate.Aggregate(events, aggregate.ByModel, time.UTC, nil)
			if err != nil {
				t.Fatal(err)
			}
			tt, f := renderDashboardReport(t, a, nil)
			table, visible := tt.AccessByRole(ui.RoleTable, "Aggregation")
			_, chart := tt.AccessByRole(ui.RoleHeading, "Usage by model")
			if name == "" {
				if visible || chart || !tt.HasText("No usage in this range") {
					t.Fatalf("empty report still renders a category or footer: %v", tt.Texts())
				}
				return
			}
			if !visible || !chart || table.RowCount != 3 || tt.HasText("No usage in this range") {
				t.Errorf("want header, one data row, one footer and a populated chart; table=%+v chart=%t", table, chart)
			}
			if name == "合计" {
				for _, tc := range []struct {
					locale, heading, footer string
					dark                    bool
				}{{"en", "Aggregation", "Total", false}, {"zh-Hans", "聚合", "合计", true}, {"en", "Aggregation", "Total", true}, {"zh-Hans", "聚合", "合计", false}} {
					tt.SetLocale(tc.locale)
					tt.SetDark(tc.dark)
					tt.Frame()
					labels := dashboardColumn(t, tt, tc.heading, 1)
					if len(labels) != 2 || labels[0] != name || labels[1] != tc.footer {
						t.Errorf("locale=%s dark=%t: data and footer labels = %v, want %q and %q", tc.locale, tc.dark, labels, name, tc.footer)
					}
				}
			}

			var selectable int
			for _, n := range tt.AccessAll() {
				if n.Role == ui.RoleRow && n.Focusable {
					selectable++
				}
			}
			if selectable != 1 {
				t.Errorf("focusable data rows = %d, want 1", selectable)
			}
			row, ok := tt.AccessByRole(ui.RoleRow, *a.Groups[0].Label)
			if !ok || !row.Focusable || row.Offscreen {
				t.Fatalf("missing data row: %+v", row)
			}
			tt.ClickAt(row.Bounds.X+28, row.Bounds.Y+row.Bounds.H/2)
			eventuallyFrame(t, tt, func() bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.filter.Model != nil && *f.filter.Model == a.Groups[0].Key
			})
		})
	}
}

func TestDashboardEmptyAndUnknownAreDifferent(t *testing.T) {
	unknown := aggregate.Group{Key: "unknown-model", UnknownPricing: true, CostPartiallyUnknown: true, Requests: 1,
		Tokens:        model.BigTokenCounts{Input: bigint.FromUint64(7)},
		UnknownTokens: model.BigTokenCounts{Input: bigint.FromUint64(7)}}
	for _, tc := range []struct {
		title, wanted, excluded string
		groups                  []aggregate.Group
		total                   aggregate.Group
	}{
		{"empty", "No usage in this range", "Unknown", nil, aggregate.Group{}},
		{"unpriced", "Unknown", "No usage in this range", []aggregate.Group{unknown}, unknown},
	} {
		t.Run(tc.title, func(t *testing.T) {
			f := &usageFixture{r: report.SummaryReport{QueryID: "frozen", PricingRevision: "p1", By: aggregate.ByModel, Groups: tc.groups, Totals: tc.total}}
			con := controller.New(controller.Deps{Context: t.Context(), Query: f})
			defer con.Close()
			<-con.Refresh(controller.RefreshFilter)
			tt := newViewTester(readyRoot(t, &Business{Dashboard: con}).Render, 980, 620)
			tt.SetLocale("en")
			present(t, tt, tc.wanted)
			absent(t, tt, tc.excluded)
		})
	}
}
