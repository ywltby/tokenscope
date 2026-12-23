package views

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/locales"
)

func TestAggregatedCostPopoversDoNotDrillOnClick(t *testing.T) {
	b, data := testUsage(t)
	tt := newViewTester(readyRoot(t, b).Render, 1280, 820)
	tt.SetLocale("en")
	row, ok := tt.AccessByRole(ui.RoleRow, "Confirmed model")
	for i := 0; (!ok || row.Bounds.Y > 780) && i < 8; i++ {
		tt.Scroll(18, 755, 0, 275)
		row, ok = tt.AccessByRole(ui.RoleRow, "Confirmed model")
	}
	if !ok || row.Bounds.Y > 780 {
		t.Fatalf("native table row is not visible: %+v", row)
	}
	var cost ui.Rect
	for _, node := range tt.AccessAll() {
		if node.Name == "$1.01" && node.Role == ui.RoleButton &&
			node.Bounds.Y >= row.Bounds.Y && node.Bounds.Y+node.Bounds.H <= row.Bounds.Y+row.Bounds.H {
			cost = node.Bounds
			break
		}
	}
	if cost.W == 0 {
		t.Fatal("row cost button is missing")
	}
	tt.ClickAt(cost.X+cost.W/2, cost.Y+cost.H/2)
	present(t, tt, "Row cost")
	if v := strings.Join(tt.Texts(), " "); strings.Contains(v, "Clear drilldown") {
		t.Fatalf("row drill-down activated from amount: %s", v)
	}
	data.mu.Lock()
	defer data.mu.Unlock()
	if data.filter.Model != nil {
		t.Fatalf("row drill-down reached backend: %+v", data.filter)
	}
}

func TestUnpricedTokenCountsAreGrouped(t *testing.T) {
	m := locales.In("en")
	row := query.EventRow{Input: bigint.FromUint64(12345), CacheRead: bigint.FromUint64(2000000)}
	details := eventCost(row, m, "en").Details
	if !slices.Contains(details, "Unpriced tokens: 2,012,345") ||
		!slices.Contains(details, "Input (excluding cache) 12,345 · Output 0 · Cache write 0 · Cache hit 2,000,000") {
		t.Fatalf("unpriced breakdown = %v", details)
	}
}

func TestEventCostDisclosesEstimatedWriteAndSameAsInput(t *testing.T) {
	m := locales.In("en")
	tokens := bigint.FromUint64(2000000)
	rate, err := decimal.ParseInput("3.75")
	if err != nil {
		t.Fatal(err)
	}
	subtotal, err := decimal.ParseInput("7.5")
	if err != nil {
		t.Fatal(err)
	}
	row := query.EventRow{CostUSD: &subtotal, CostBreakdown: &query.EventCostBreakdown{
		CacheWriteSplitEstimated: true,
		Lines: []query.EventCostLine{
			{Kind: pricing.CostCacheWrite, Tokens: tokens, UnitPrice: &rate, Subtotal: subtotal, Priced: true},
			{Kind: pricing.CostCacheRead, Tokens: tokens, UnitPrice: &rate, Subtotal: subtotal, RateKind: pricing.RateSameAsInput, Priced: true},
		},
	}}
	got := eventCost(row, m, "en")
	for _, want := range []string{m.CacheWriteTierEstimate(), "Cache hit · Same as input"} {
		if !slices.Contains(got.Details, want) {
			t.Errorf("missing %q from %v", want, got.Details)
		}
	}
	if len(got.Formulas) != 2 || got.Formulas[0].Tokens != "2000000" ||
		got.Formulas[0].UnitPrice != "3.75" || got.Formulas[0].Subtotal != "7.5" {
		t.Fatalf("estimated cache write lost exact calculation: %+v", got)
	}
	row.CostBreakdown.CacheWriteSplitEstimated = false
	if slices.Contains(eventCost(row, m, "en").Details, m.CacheWriteTierEstimate()) {
		t.Fatal("known cache tier was marked estimated")
	}
}

func TestEventCostExplainsOfficialOrHighestFallback(t *testing.T) {
	amount, err := decimal.ParseInput("1.23456789")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, lang, authority, explanation string
	}{
		{"official_zh", "zh-Hans", `,"official":true`, "官方渠道参考价"},
		{"official_en", "en", `,"official":true`, "Official channel reference price"},
		{"fallback_zh", "zh-Hans", `,"official":false`, "未确认可用官方渠道，按最高费用估算"},
		{"fallback_en", "en", `,"official":false`, "No confirmed official channel; estimated using the highest cost."},
		{"legacy_fallback", "en", "", "No confirmed official channel; estimated using the highest cost."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var matched pricing.MatchedCandidate
			if err := json.Unmarshal([]byte(`{"raw_key":"anthropic/claude-example","source":"models.dev","channel":"anthropic","reason":"highest_partial_cost","schedule_label":"Evening","schedule_timezone":"Asia/Shanghai"`+tc.authority+`}`), &matched); err != nil {
				t.Fatal(err)
			}
			segment, warning := "Long context", "Missing cache price"
			row := query.EventRow{CostUSD: &amount, CostBreakdown: &query.EventCostBreakdown{
				Matched: &matched, SegmentLabel: &segment, ExcludedCandidateWarning: &warning,
			}}
			got := eventCost(row, locales.In(tc.lang), tc.lang)
			for _, want := range []string{tc.explanation, "anthropic/claude-example · models.dev", "anthropic", "Evening", "Asia/Shanghai", segment, warning} {
				if !slices.Contains(got.Details, want) {
					t.Errorf("missing %q from %v", want, got.Details)
				}
			}
			if slices.Contains(got.Details, matched.Reason) {
				t.Errorf("internal selection reason leaked into explanation: %v", got.Details)
			}
			if got.Amount != "1.23456789" || !got.Partial {
				t.Fatalf("selection explanation changed the cost or completeness: %+v", got)
			}
		})
	}
}

func TestEventCostDistinguishesAssumedCacheZeroFromExplicitFree(t *testing.T) {
	zero := new(decimal.Decimal)
	for _, lang := range []struct {
		tag, warning, annotation string
	}{
		{"zh-Hans", "缺失缓存价按 0 估算", "按 0 估算"},
		{"en", "Missing cache prices estimated as 0", "Estimated as 0"},
	} {
		for _, kind := range []pricing.CostLineKind{pricing.CostCacheRead, pricing.CostCacheWrite} {
			for _, assumed := range []bool{true, false} {
				name := lang.tag + "/" + string(kind) + "/explicit_free"
				rateKind := pricing.RateFixed
				if assumed {
					name = lang.tag + "/" + string(kind) + "/assumed_zero"
					rateKind = pricing.RateAssumedZero
				}
				t.Run(name, func(t *testing.T) {
					row := query.EventRow{CostUSD: zero, CostBreakdown: &query.EventCostBreakdown{
						Matched:                 &pricing.MatchedCandidate{Official: true, RawKey: "openai/gpt-example", Source: "models.dev"},
						CachePriceZeroEstimated: assumed, Complete: !assumed,
						Lines: []query.EventCostLine{{Kind: kind, Tokens: bigint.FromUint64(1000), UnitPrice: zero,
							Priced: true, RateKind: rateKind}},
					}}
					got := eventCost(row, locales.In(lang.tag), lang.tag)
					if slices.Contains(got.Details, lang.warning) != assumed {
						t.Errorf("assumed=%t, missing-cache disclosure in %v", assumed, got.Details)
					}
					if len(got.Formulas) != 1 || strings.Contains(got.Formulas[0].Label, lang.annotation) != assumed {
						t.Fatalf("assumed=%t, formula must distinguish estimated and explicit zero: %+v", assumed, got.Formulas)
					}
					if got.Amount != "0" || got.Partial != assumed || got.Formulas[0].UnitPrice != "0" || got.Formulas[0].Subtotal != "0" {
						t.Fatalf("zero-price disclosure changed backend values: %+v", got)
					}
				})
			}
		}
	}
}

func TestPricesExposeExactSegmentAndScheduleRuleDetails(t *testing.T) {
	rate, err := decimal.ParseInput("0.1234567890123456789")
	if err != nil {
		t.Fatal(err)
	}
	label, zone, high := "Long context", "Asia/Shanghai", uint64(272001)
	entry := pricing.PricingEntry{Prefix: "example/pricing", Source: "external", HasTieredPricing: true,
		Segments: []pricing.PriceSegment{{Label: &label, MinTokens: 0, MaxTokens: &high,
			Prices: pricing.PriceRates{Input: pricing.FixedRate(rate)}}},
		Schedules: []pricing.PriceSchedule{{Timezone: &zone, Periods: []pricing.SchedulePeriod{
			{StartTime: "09:00", EndTime: "18:00", Weekdays: []string{"mon"}, Prices: pricing.PriceRates{Input: pricing.FixedRate(rate)}},
		}}},
	}
	view := &SettingsView{}
	tt := newViewTester(func(c *ui.Context) {
		view.priceRows(c, locales.In("en"), "en", false,
			Result[report.PricingView]{Value: report.PricingView{Entries: []pricing.PricingEntry{entry}}}, 360)
	}, 980, 620)
	tt.SetLocale("en")
	click(t, tt, "Segment · Schedule")
	for _, label := range []string{"Long context", "0 to below 272,001 tokens", "Asia/Shanghai", "09:00–18:00 · mon",
		"Input · $0.1234567890123456789"} {
		present(t, tt, label)
	}
	tt.Key(0, ui.KeyEscape)
	absent(t, tt, "Long context")
}
