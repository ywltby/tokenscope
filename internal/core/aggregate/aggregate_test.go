package aggregate

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
)

func mustAmount(t *testing.T, text string) decimal.Decimal {
	t.Helper()
	d, err := decimal.ParseStored(text)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func withPrice(t *testing.T, p *pricing.Pricing, model string, rate string) {
	t.Helper()
	p.AddEntry(pricing.Entry{Display: model, Tier: pricing.TierExternal, Plan: pricing.PricePlan{
		Base: pricing.PriceRates{Input: pricing.FixedRate(mustAmount(t, rate))},
	}})
}

func TestQoderUnallocatedUsageSurvivesMerge(t *testing.T) {
	for _, known := range []bool{false, true} {
		e := model.UsageEvent{Agent: model.QoderCN, Model: "dfmodel\nauto", ModelMissing: true, ObservedRequests: 3,
			InputTokens: 60, OutputTokens: 10, CacheWriteTokens: 5, CacheReadTokens: 40}
		rows := []model.SessionRequest{{Model: "dfmodel"}, {Model: "auto"}, {Model: "auto"}}
		if known {
			rows[2] = model.SessionRequest{Model: "auto", Input: 30, Output: 6, Read: 10, Known: true}
		}
		detail, err := model.NewSessionUsage(rows, e.TokenCounts())
		if err != nil {
			t.Fatal(err)
		}
		e.SessionUsage = detail
		for _, by := range []GroupBy{ByModel, ByDay, ByProject, ByAgent} {
			state := NewState(by, time.UTC, nil)
			part := state.NewDetailState()
			if err := part.PushEvent(e); err != nil {
				t.Fatal(err)
			}
			frozen, _ := part.FreezeDetails()
			if err := state.MergeDetails(frozen); err != nil {
				t.Fatal(err)
			}
			a, err := state.Finish()
			if err != nil || a.Totals.Requests != 3 || a.Totals.PartialUsage ||
				!reflect.DeepEqual(a.Totals.Tokens, e.TokenCounts().ToBig()) || a.Totals.UnknownTokens.Total().String() != "115" {
				t.Fatalf("%s: session totals changed: %+v / %v", by, a.Totals, err)
			}
			if by != ByModel {
				if len(a.DataGroups()) != 1 || a.DataGroups()[0].Tokens.Total().String() != "115" {
					t.Fatalf("%s: split session %+v", by, a.DataGroups())
				}
				continue
			}
			if len(a.DataGroups()) != 2 {
				t.Fatal(a.DataGroups())
			}
			for _, g := range a.DataGroups() {
				want := "0"
				if known && *g.Label == "auto" {
					want = "46"
				}
				if !g.PartialUsage || g.Tokens.Total().String() != want || g.Requests != map[string]uint64{"dfmodel": 1, "auto": 2}[*g.Label] {
					t.Fatalf("unverified allocation: %+v", g)
				}
			}
		}
	}
}

func TestRoutedModelLabels(t *testing.T) {
	p := pricing.New()
	for _, tc := range []struct{ raw, label, key string }{
		{"commandcode-plan/deepseek/deepseek-v4.1-flash", "DeepSeek V4.1 Flash", "deepseek/deepseekv41flash"},
		{"outer/relay/deepseek/deepseek-v4.1-flash", "DeepSeek V4.1 Flash", "deepseek/deepseekv41flash"},
		{"deepseek/deepseek-v4.1-flash", "DeepSeek V4.1 Flash", "deepseek/deepseekv41flash"},
		{"deepseek-v4.1-flash", "DeepSeek V4.1 Flash", "deepseek/deepseekv41flash"},
		{"relay/deepseek-v4.1-flash", "DeepSeek V4.1 Flash", "deepseek/deepseekv41flash"},
		{"group/deepseek-v4-1-flash", "DeepSeek V4.1 Flash", "deepseek/deepseekv41flash"},
		{"auto/DeepSeek_V4.1_Flash", "DeepSeek V4.1 Flash", "deepseek/deepseekv41flash"},
		{"cafecode/deepseek-v4.1-flash", "DeepSeek V4.1 Flash", "deepseek/deepseekv41flash"},
		{"DeepSeek-V4-Flash", "DeepSeek V4 Flash", "deepseek/deepseekv4flash"},
		{"deepseek-v4.1-flash-1017", "DeepSeek V4.1 Flash 1017", "deepseek/deepseekv41flash1017"},
		{"remote-magpie/modelarts-maas/deepseek-v4.1-flash-1017", "DeepSeek V4.1 Flash 1017", "deepseek/deepseekv41flash1017"},
		{"auto/GLM-5.3-Flash", "GLM-5.3-Flash", "zhipuai/glm53flash"},
		{"remote-magpie/modelarts-maas/glm-5.3", "GLM-5.3", "zhipuai/glm53"},
		{"stepfun-cn/step-5-preview", "Step 5 Preview", "stepfun/step5preview"},
		{"relay/deepseek/deepseek-v4.1-flash-1017", "DeepSeek V4.1 Flash 1017", "deepseek/deepseekv41flash1017"},
		{"relay/deepseek/deepseek-v4.1-flash:thinking", "deepseek-v4.1-flash:thinking", "relay/deepseek/deepseekv41flash:thinking"},
		{"relay/vendor/X-y_Z.1-preview:free", "X-y_Z.1-preview:free", "relay/vendor/xyz1preview:free"},
		{"a/private-model", "private-model", "a/privatemodel"},
		{"b/private-model", "private-model", "b/privatemodel"},
		{"relay/", "relay/", "relay/"},
	} {
		key := p.StatsModelKey(tc.raw)
		label := ModelLabel(key, tc.raw, p)
		if label != tc.label || key != tc.key || p.StatsModelKey(key) != key {
			t.Errorf("model %q: key=%q label=%q, want %q %q", tc.raw, key, label, tc.key, tc.label)
		}
	}
	if p.CanonicalModelIdentity("commandcode-plan/deepseek/deepseek-v4.1-flash") == p.CanonicalModelIdentity("deepseek-v4.1-flash") {
		t.Fatal("stats mapping changed coverage identity")
	}
}

func TestAggregateFourDimensionsKeepExactUnroundedCosts(t *testing.T) {
	p := pricing.New()
	withPrice(t, p, "v/adjacent-a", "0.1234567890123456789")
	withPrice(t, p, "v/adjacent-b", "0.1234567890123456790")
	first := time.Date(2026, 12, 1, 23, 59, 0, 0, time.UTC)
	second := first.Add(2 * time.Minute)
	rows := []model.UsageEvent{
		{TS: first, Agent: model.ClaudeCode, Model: "v/adjacent-a", Project: "C:/fixture/A", InputTokens: 1_000_000},
		{TS: second, Agent: model.Codex, Model: "v/adjacent-b", Project: "/fixture/B", InputTokens: 1_000_000},
		{TS: second, Agent: model.ClaudeCode, Model: "v/Adjacent_A", Project: "C:/fixture/A", InputTokens: 1_000_000},
	}
	for _, by := range []GroupBy{ByDay, ByModel, ByProject, ByAgent} {
		t.Run(string(by), func(t *testing.T) {
			for j := 0; j < 2; j++ {
				got, err := Aggregate(rows, by, time.UTC, p)
				if err != nil {
					t.Fatal(err)
				}
				total := got.Totals
				if got.By != by || len(got.Groups) != 3 || got.Groups[2].Key != "合计" || total.Requests != 3 || total.Tokens.Input.String() != "3000000" ||
					total.CostUSD.String() != "0.3703703670370370368" || total.TotalCostUSD == nil || total.TotalCostUSD.Cmp(total.CostUSD) != 0 || !total.HasEstimatedCost || total.UnknownPricing {
					t.Fatalf("%s / order %d aggregate mutated exact accounting: %+v", by, j, got)
				}
				if got.Groups[0].Key >= got.Groups[1].Key {
					t.Fatalf("nonstable group order: %+v", got.Groups)
				}
				if by == ByProject && (got.Groups[0].Label == nil || *got.Groups[0].Label != "B" || *got.Groups[1].Label != "A") {
					t.Errorf("project labels discarded paths or last components: %+v", got.Groups)
				}
				slices.Reverse(rows)
			}
		})
	}
}

func TestAggregateOnlyValidatesOutputAfterExactIntermediateSum(t *testing.T) {
	p := pricing.New()
	a, b := mustAmount(t, "6e999"), mustAmount(t, "4e999")
	for _, by := range []GroupBy{ByDay, ByModel, ByProject, ByAgent} {
		s := NewState(by, time.UTC, p)
		for i, cost := range []decimal.Decimal{a, b} {
			day, raw := "2026-12-01", "first"
			if i == 1 {
				day, raw = "2026-12-02", "second"
			}
			if err := s.PushRollup(RollupContribution{Day: day, App: model.ClaudeCode, Model: raw, Requests: 1, SourceCostUSD: &cost}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.Finish()
		if err != nil || got.Totals.TotalCostUSD == nil || got.Totals.TotalCostUSD.String() != "1e1000" {
			t.Fatalf("early bounds or rounding for %s: %+v %v", by, got, err)
		}
	}
	s := NewState(ByDay, time.UTC, p)
	outOfWire := mustAmount(t, "1e1000")
	for i := 0; i < 10; i++ {
		if err := s.PushRollup(RollupContribution{Day: "2026-12-01", App: model.ClaudeCode, Model: "m", Requests: 1, SourceCostUSD: &outOfWire}); err != nil {
			t.Fatalf("intermediate overflow before final validation, item=%d: %v", i, err)
		}
	}
	if _, err := s.Finish(); err == nil {
		t.Fatal("wire bounds failed to reject final 1e1001")
	}
}

func TestAggregateCoverageUsesSourceDayAndBillingIdentityNotGroupingAlias(t *testing.T) {
	p := pricing.New()
	state := NewState(ByModel, time.UTC, p)
	cutoff := time.Date(2026, 12, 1, 16, 1, 0, 0, time.UTC)
	state.SetCoveredDetail([]CoveredBucket{{Day: "2026-12-02", SourceTZ: "Asia/Shanghai", ModelIdentity: p.CanonicalModelIdentity("tencent/hy3"), App: model.ClaudeCode, Since: &cutoff}})
	for _, event := range []Event{
		{TS: cutoff, Agent: model.ClaudeCode, Model: "tencent/hy3", Tokens: model.TokenCounts{Input: 111}},
		{TS: cutoff, Agent: model.ClaudeCode, Model: "tencent/hy3:free", Tokens: model.TokenCounts{Input: 7}},
		{TS: cutoff.Add(time.Nanosecond), Agent: model.ClaudeCode, Model: "tencent/hy3", Tokens: model.TokenCounts{Input: 8}},
	} {
		if err := state.Push(event); err != nil {
			t.Fatal(err)
		}
	}
	sourceCost := mustAmount(t, "0.4999999999999999999")
	if err := state.PushRollup(RollupContribution{Day: "2026-12-02", SourceTZ: "Asia/Shanghai", App: model.ClaudeCode, Model: "tencent/hy3", Requests: 42, Tokens: model.TokenCounts{Input: 100}, SourceCostUSD: &sourceCost}); err != nil {
		t.Fatal(err)
	}
	got, err := state.Finish()
	if err != nil || len(got.Groups) != 2 {
		t.Fatalf("aggregate = %+v, %v", got, err)
	}
	g := got.Groups[0]
	if g.Key != "tencent/hy3" || g.Label == nil || *g.Label != "Hy3" || g.Requests != 44 || g.Tokens.Input.String() != "115" || g.UnknownTokens.Input.String() != "15" ||
		g.CostDetail != "mixed" || g.SourceCostState != "full" || g.SourceCostUSD == nil || g.SourceCostUSD.Cmp(sourceCost) != 0 || len(g.Agents) != 0 {
		t.Fatalf("covered inclusion/timezone/fee semantics broken: %+v", g)
	}
}

func TestRollupUnpricedReasonBelongsToCurrentContribution(t *testing.T) {
	p := pricing.New()
	withPrice(t, p, "priced", "2")
	usd, zero := decimal.FromUint64(3), decimal.FromUint64(0)
	for _, tc := range []struct {
		name, detail, model, coverage, unpriced, reason, total string
		cost                                                   *decimal.Decimal
		missingDetail                                          bool
	}{
		{"recorded", "missing", "daily", "full", "7", "", "3", &usd, true},
		{"same model", "daily", "daily", "full", "7", "", "3", &usd, true},
		{"explicit zero", "missing", "daily", "full", "7", "", "0", &zero, true},
		{"estimated", "missing", "priced", "absent", "7", "", "0.000038", nil, true},
		{"unpriced", "missing", "daily", "absent", "26", "mixed", "", nil, true},
		{"daily only missing", "priced", "daily", "absent", "19", "rollup_only", "0.000014", nil, false},
	} {
		for _, by := range []GroupBy{ByDay, ByModel, ByAgent, ByProject} {
			for _, first := range []bool{false, true} {
				s := NewState(by, time.UTC, p)
				event := Event{TS: time.Date(2026, 7, 17, 10, 0, 0, 0, time.UTC), Model: tc.detail, Agent: model.ClaudeCode, Project: model.UnknownProject, Tokens: model.TokenCounts{Input: 7}}
				rollup := RollupContribution{Day: "2026-07-17", SourceTZ: "UTC", Model: tc.model, App: model.ClaudeCode, Requests: 1, Tokens: model.TokenCounts{Input: 19}, SourceCostUSD: tc.cost}
				if first {
					if err := s.PushRollup(rollup); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.Push(event); err != nil {
					t.Fatal(err)
				}
				if !first {
					if err := s.PushRollup(rollup); err != nil {
						t.Fatal(err)
					}
				}
				agg, err := s.Finish()
				if err != nil {
					t.Fatal(err)
				}
				g := agg.Totals
				wire, err := json.Marshal(agg)
				if err != nil {
					t.Fatal(err)
				}
				var restored Aggregated
				if err := json.Unmarshal(wire, &restored); err != nil || !reflect.DeepEqual(restored, agg) {
					t.Errorf("%s by %s rollup first=%v: group changed on JSON round trip: %v", tc.name, by, first, err)
				}
				total := ""
				if g.TotalCostUSD != nil {
					total = g.TotalCostUSD.String()
				}
				requests, daily := g.UnpricedSources()
				if !g.UnknownPricing || !g.CostPartiallyUnknown || requests != tc.missingDetail || daily != (tc.reason != "") ||
					g.UnknownReason != tc.reason || g.SourceCostState != tc.coverage ||
					g.UnknownTokens.Total().String() != tc.unpriced || g.Tokens.Total().String() != "26" || total != tc.total {
					t.Errorf("%s by %s rollup first=%v: cost=%s unknown=%s reason=%q coverage=%q", tc.name, by, first, total, g.UnknownTokens.Total(), g.UnknownReason, g.SourceCostState)
				}
			}
		}
	}
}

func TestAggregateDataGroupsDistinguishALiteralTotalAndKeepWireShape(t *testing.T) {
	for _, by := range []GroupBy{ByDay, ByModel, ByProject, ByAgent} {
		events := []model.UsageEvent{
			{Agent: model.ClaudeCode, TS: time.Unix(1700000000, 0), Model: "合计", Project: "合计", InputTokens: 7},
			{Agent: model.Codex, TS: time.Unix(1700086400, 0), Model: "other", Project: "other", OutputTokens: 3},
		}
		for n := range 3 {
			a, err := Aggregate(events[:n], by, time.UTC, nil)
			if err != nil {
				t.Fatal(err)
			}
			data := a.DataGroups()
			if len(data) != n || len(a.Groups) != n+1 || a.Groups[n].Key != "合计" || a.Totals.isTotal || !a.Groups[n].isTotal {
				t.Fatalf("by=%s n=%d: body/compatibility footer mismatch %+v", by, n, a)
			}
			if n == 1 && (by == ByModel || by == ByProject) && (data[0].Key != "合计" || data[0].isTotal) {
				t.Fatalf("literal total filtered as a footer: %+v", data)
			}
			if len(DataGroups(data)) != n || cap(data) != n {
				t.Fatal("a real row was lost or the compatibility footer can be overwritten")
			}
			with, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			var decoded Aggregated
			if err := json.Unmarshal(with, &decoded); err != nil || len(decoded.DataGroups()) != n || len(decoded.Groups) != n+1 {
				t.Fatalf("by=%s n=%d: JSON round trip lost footer role: rows=%d err=%v", by, n, len(decoded.DataGroups()), err)
			}
			if n == 1 && (by == ByProject || by == ByModel) && decoded.DataGroups()[0].Key != "合计" {
				t.Fatalf("JSON round trip lost the real group: %+v", decoded.DataGroups())
			}

			a.Groups[n].isTotal = false
			without, err := json.Marshal(a)
			if err != nil || string(with) != string(without) || len(DataGroups(a.Groups)) != n+1 {
				t.Fatalf("internal row role altered the wire format or a key was treated as a marker: %s / %s / %v", with, without, err)
			}
		}
	}
}

func TestAggregateCostDetailIsIndependentOfPushOrder(t *testing.T) {
	request := Event{
		TS: time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC), Agent: model.ClaudeCode, Model: "fixture/model",
		Tokens: model.TokenCounts{Input: 7},
	}
	rollup := RollupContribution{
		Day: "2026-12-03", SourceTZ: "UTC", App: request.Agent, Model: request.Model, Requests: 2,
		Tokens: model.TokenCounts{Input: 10},
	}
	for _, tc := range []struct {
		name        string
		rollupFirst bool
	}{
		{name: "request first"},
		{name: "rollup first", rollupFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := NewState(ByDay, time.UTC, nil)
			push := []func() error{
				func() error { return state.Push(request) },
				func() error { return state.PushRollup(rollup) },
			}
			if tc.rollupFirst {
				slices.Reverse(push)
			}
			for _, f := range push {
				if err := f(); err != nil {
					t.Fatal(err)
				}
			}
			got, err := state.Finish()
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Groups) != 2 || got.Groups[0].Key != rollup.Day {
				t.Fatalf("want one day group and the total, got %+v", got.Groups)
			}
			if group := got.Groups[0]; group.CostDetail != "mixed" || got.Totals.CostDetail != "mixed" {
				t.Errorf("group CostDetail = %q, total CostDetail = %q, want both mixed", group.CostDetail, got.Totals.CostDetail)
			}
			if got.Totals.Requests != 3 || got.Totals.Tokens.Input.String() != "17" {
				t.Errorf("want 3 requests and 17 input tokens, got %+v", got.Totals)
			}
		})
	}
}

func TestDecodedGroupRequiresAnExactFooter(t *testing.T) {
	label := "合计"
	total := Group{Key: label, Requests: 1}
	for _, row := range []Group{{Key: label, Label: &label, Requests: 1}, {Key: label, Requests: 2}} {
		wire, err := json.Marshal(Aggregated{By: ByModel, Groups: []Group{row}, Totals: total})
		if err != nil {
			t.Fatal(err)
		}
		var decoded Aggregated
		if err := json.Unmarshal(wire, &decoded); err != nil || len(decoded.DataGroups()) != 1 {
			t.Fatalf("unmatched last row must remain data: %s, %v", wire, err)
		}
	}
}

func TestAggregateDistinguishesIncludedFreeAndUnknownFromSourceCosts(t *testing.T) {
	p := pricing.New()
	withPrice(t, p, "test/explicit-free", "0")
	state := NewState(ByModel, time.UTC, p)
	at := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	for _, e := range []Event{
		{TS: at, Agent: model.ClaudeCode, Model: "test/explicit-free", Tokens: model.TokenCounts{Input: 10, Output: 7}},
		{TS: at, Agent: model.ClaudeCode, Model: "test/unpriced-zero"},
		{TS: at, Agent: model.AntigravityCLI, Model: "UNKNOWN", Tokens: model.TokenCounts{Input: 3}},
	} {
		if err := state.Push(e); err != nil {
			t.Fatal(err)
		}
	}
	zero := mustAmount(t, "0")
	explicit := RollupContribution{Day: "2026-12-03", SourceTZ: "Asia/Shanghai", App: model.Codex, Model: "legacy/m", Requests: 4, Tokens: model.TokenCounts{Input: 42}, SourceCostUSD: &zero}
	parts := PriceRollup(explicit, p)
	if !parts.CostUSD.IsZero() || parts.HasEstimatedCost || !parts.UnknownTokens.Total().IsZero() {
		t.Fatalf("explicit source zero re-estimated or counted unknown: %+v", parts)
	}
	if err := state.PushRollup(explicit); err != nil {
		t.Fatal(err)
	}
	explicit.SourceCostUSD = nil
	explicit.Requests = 2
	if err := state.PushRollup(explicit); err != nil {
		t.Fatal(err)
	}
	parts = PriceRollup(RollupContribution{Day: "2026-12-03", Model: "test/explicit-free", Tokens: model.TokenCounts{Input: 1, Output: 4}}, p)
	if !parts.CostUSD.IsZero() || !parts.HasEstimatedCost || parts.UnknownTokens.Output != 4 {
		t.Fatalf("partial zero-price rollup = %+v", parts)
	}
	got, err := state.Finish()
	if err != nil {
		t.Fatal(err)
	}
	byKey := make(map[string]Group)
	for _, g := range got.Groups {
		byKey[g.Key] = g
	}
	free := byKey["test/explicitfree"]
	if free.UnknownReason != "" || free.TotalCostUSD == nil || !free.TotalCostUSD.IsZero() || !free.HasEstimatedCost || free.UnknownTokens.Output.String() != "7" || free.CostDetail != "" || !free.CostPartiallyUnknown {
		t.Errorf("partial zero priced request = %+v", free)
	}
	miss := byKey["test/unpricedzero"]
	if miss.UnknownReason != "" || miss.TotalCostUSD != nil || !miss.UnknownPricing || miss.CostPartiallyUnknown {
		t.Errorf("zero-usage unpriced request = %+v", miss)
	}
	legacy := byKey["legacy/m"]
	if legacy.CostDetail != "rollup_only" || legacy.SourceCostState != "partial" || legacy.HasEstimatedCost || legacy.SourceCostUSD == nil || !legacy.SourceCostUSD.IsZero() || legacy.UnknownReason != "rollup_only" || legacy.UnknownTokens.Input.String() != "42" {
		t.Errorf("rollup coverage = %+v", legacy)
	}
	if unknown := byKey["unknown"]; unknown.Label == nil || *unknown.Label != "unknown" {
		t.Errorf("Antigravity sentinel borrowed a name: %+v", unknown)
	}
	if got.Totals.UnknownReason != "mixed" || got.Totals.CostDetail != "mixed" || got.Totals.SourceCostState != "partial" || len(got.Totals.Agents) != 3 {
		t.Errorf("total detail/rollup partition or agent union = %+v", got.Totals)
	}
}

func TestAggregateArbitraryTokenTotalsAndNoPartialFailedGroup(t *testing.T) {
	s := NewState(ByAgent, time.UTC, pricing.New())
	for i := 0; i < 2; i++ {
		if err := s.Push(Event{Agent: model.ClaudeCode, Tokens: model.TokenCounts{Input: math.MaxUint64}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PushRollup(RollupContribution{App: model.ClaudeCode, Requests: math.MaxUint64, Tokens: model.TokenCounts{Input: 1}}); err == nil {
		t.Fatal("requests overflow not rejected")
	}
	got, err := s.Finish()
	if err != nil || got.Totals.Requests != 2 || got.Totals.Tokens.Input.String() != "36893488147419103230" {
		t.Fatalf("failed group mutated passed amounts: %+v %v", got, err)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), `"agents":`) || strings.Contains(string(raw), `"cost_detail":`) {
		t.Fatalf("pure detail wire emitted absent metadata: %s %v", raw, err)
	}
}

func TestRollupSelectionRetainedCountsDecimalCoefficients(t *testing.T) {
	s := RollupSelection{Contributions: make([]RollupContribution, 1, 3)}
	base, err := s.RetainedBytes()
	if err != nil {
		t.Fatal(err)
	}
	cost := mustAmount(t, "0.123456789012345678901234567890123456789")
	s.Contributions[0].SourceCostUSD = &cost
	total, err := s.RetainedBytes()
	if err != nil || cost.HeapBytes() == 0 || total-base < cost.HeapBytes() {
		t.Fatalf("opaque decimal heap omitted from rollup selection: base=%d total=%d heap=%d err=%v", base, total, cost.HeapBytes(), err)
	}
}
