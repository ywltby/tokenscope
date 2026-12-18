package pricing

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/catalog"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

func coreRate(t *testing.T, s string) RateSpec {
	t.Helper()
	d, err := decimal.ParseStored(s)
	if err != nil {
		t.Fatal(err)
	}
	return FixedRate(d)
}

func coreTime(t *testing.T, s string) time.Time {
	t.Helper()
	out, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func coreText(s string) *string { return &s }

func TestCodeBuddyCustomModelPriceRetainsSourceScope(t *testing.T) {
	p := New()
	rates := PriceRates{Input: coreRate(t, "2"), Output: coreRate(t, "0")}
	coreAdd(p, "deepseek-flash", TierExternal, rates)
	coreAdd(p, "unknown", TierExternal, rates)
	usage := model.TokenCounts{Input: 1_000_000}
	at := coreTime(t, "2026-12-09T08:00:00Z")
	coreWant(t, p.EstimateForAgent(model.CodeBuddyCLI, "custom-local:deepseek-flash", usage, at), "2", "deepseek-flash", MatchFull, true)
	for _, raw := range []string{"unknown", "custom-local:unknown", "custom-local:"} {
		if got := p.EstimateForAgent(model.CodeBuddyCLI, raw, usage, at); got != nil {
			t.Errorf("placeholder or empty custom model %q received price %+v", raw, got)
		}
	}
}

func coreAdd(p *Pricing, display string, tier uint8, rates PriceRates) {
	p.AddEntry(Entry{Display: display, Tier: tier, Plan: PricePlan{Base: rates}})
}

func coreWant(t *testing.T, got *CostEstimate, cost, display string, mode MatchMode, complete bool) {
	t.Helper()
	if got == nil || got.Matched == nil || got.Cost.String() != cost || got.Matched.RawKey != display || got.Matched.MatchMode != mode || got.Complete != complete {
		t.Fatalf("estimate=%+v want cost=%s display=%q mode=%s complete=%t", got, cost, display, mode, complete)
	}
}

func TestPricingCoreRetainsAdjacentExactQuotesAndRejectsPartialWinner(t *testing.T) {
	p := New()
	coreAdd(p, "mdl/gpt5", TierModelsDev, PriceRates{Input: coreRate(t, "0.1234567890123456789"), Output: coreRate(t, "0")})
	coreAdd(p, "gpt5", TierExternal, PriceRates{Input: coreRate(t, "0.1234567890123456788"), Output: coreRate(t, "0")})
	coreAdd(p, "or/gpt5", TierOpenRouter, PriceRates{Input: coreRate(t, "100")})
	ts := coreTime(t, "2026-11-05T15:00:00.012Z")
	got := p.Estimate("Gpt-5", model.TokenCounts{Input: 1_000_000, Output: 1}, ts)
	coreWant(t, got, "0.1234567890123456789", "mdl/gpt5", MatchFull, true)
	m := got.Matched
	if m.CandidateCount != 3 || m.CompleteCandidateCount != 2 || m.IncompleteCandidateCount != 1 ||
		m.IncompleteCandidatesExcluded != 1 || m.Reason != "highest_complete_cost" || m.RequestAt == nil ||
		*m.RequestAt != "2026-11-05T15:00:00.012Z" || got.ExcludedCandidateWarning == nil || !strings.Contains(*got.ExcludedCandidateWarning, "or/gpt5") {
		t.Fatalf("candidate metadata %+v, estimate %+v", m, got)
	}
	coreAdd(p, "gpt5", TierExternal, PriceRates{Input: coreRate(t, "0.1234567890123456789"), Output: coreRate(t, "0")})
	coreWant(t, p.Estimate("gpt5", model.TokenCounts{Input: 1_000_000, Output: 1}, ts),
		"0.1234567890123456789", "gpt5", MatchFull, true)
}

func TestPricingCorePrefixOnlyAtExplicitBoundariesAndStages(t *testing.T) {
	p := New()
	for _, e := range []struct{ id, price string }{
		{"gpt", "2"}, {"gpt5", "5"}, {"gpt-5:free", "0"}, {"provider/gpt50:free", "3"},
		{"gpt50", "1"}, {"provider/y-5", "5"}, {"y", "5"},
	} {
		coreAdd(p, e.id, TierModelsDev, PriceRates{Input: coreRate(t, e.price)})
	}
	used := model.TokenCounts{Input: 1_000_000}
	at := time.Unix(0, 0)
	coreWant(t, p.Estimate("gpt-500", used, at), "2", "gpt", MatchPrefix, true)
	if p.Estimate("GPT500", used, at) != nil || p.Estimate("bad/---", used, at) != nil {
		t.Fatal("unbounded prefix or empty price identity matched")
	}
	coreWant(t, p.Estimate("provider/gpt-5:thinking", used, at), "5", "gpt5", MatchFullVariantFallback, true)
	coreWant(t, p.Estimate("gpt-5-20261101:free", used, at), "0", "gpt-5:free", MatchPrefix, true)
	coreWant(t, p.Estimate("gpt-50-patch:free", used, at), "3", "provider/gpt50:free", MatchPrefix, true)
	coreWant(t, p.Estimate("gpt-50-patch:slow", used, at), "2", "gpt", MatchPrefixVariantFallback, true)
	coreWant(t, p.Estimate("y-5-patch", used, at), "5", "provider/y-5", MatchPrefix, true)
}

func TestPricingCoreTimeRulesFieldFallbackAndWinnerDiagnostics(t *testing.T) {
	p := New()
	entry := Entry{Display: "time-model", Tier: TierExternal, Plan: PricePlan{
		Base: PriceRates{Input: coreRate(t, "100")},
		Schedules: []PriceSchedule{
			{Label: coreText("empty"), Timezone: coreText("america/new_york")},
			{Label: coreText("low"), Timezone: coreText("America/New_York"), Prices: PriceRates{Output: coreRate(t, "5")},
				Periods: []SchedulePeriod{{StartTime: "09:00", EndTime: "10:00", Weekdays: []string{"mon"}, Prices: PriceRates{Input: coreRate(t, "1")}}}},
			{Label: coreText("partial"), Periods: []SchedulePeriod{{StartTime: "13:00", EndTime: "14:00", Prices: PriceRates{Input: coreRate(t, "500")}}}},
		},
	}}
	p.AddEntry(entry)
	used := model.TokenCounts{Input: 1_000_000, Output: 1_000_000}
	at := coreTime(t, "2026-07-06T13:30:00Z")
	got := p.Estimate("time-model", used, at)
	coreWant(t, got, "6", "time-model", MatchFull, true)
	if got.ExcludedIncompleteSchedules != 1 || got.Matched.ScheduleLabel == nil || *got.Matched.ScheduleLabel != "low" ||
		got.Matched.ScheduleTimezone == nil || *got.Matched.ScheduleTimezone != "America/New_York" || got.BasisValue != 1_000_000 {
		t.Fatalf("bad time winner diagnostics: %+v / %+v", got, got.Matched)
	}
	got = p.Estimate("time-model", used, coreTime(t, "2026-07-06T14:00:00Z"))
	coreWant(t, got, "105", "time-model", MatchFull, true)
}

func TestPricingCoreCacheWriteTierAndEstimatedZeroSemantics(t *testing.T) {
	p := New()
	rates := PriceRates{
		Input: coreRate(t, "2"), CacheWrite: coreRate(t, "2.5"), CacheRead: RateSpec{Kind: RateSameAsInput},
		CacheWriteTiers: &CacheWriteTiers{FiveMin: coreRate(t, "2.5"), OneHour: coreRate(t, "4")},
	}
	top := PriceSegment{MinTokens: 3_000_001, Prices: PriceRates{CacheWrite: coreRate(t, "17")}}
	p.AddEntry(Entry{Display: "configured", Tier: TierExternal, Plan: PricePlan{Base: rates, Segments: []PriceSegment{top}}})
	at := time.Unix(0, 0)
	split := model.TokenCounts{Input: 1_000_000, CacheRead: 1_000_000, CacheWrite: 1_000_000, CacheWrite5m: 500_000, CacheWrite1h: 500_000, CacheWriteSplitKnown: true}
	got := p.Estimate("configured", split, at)
	coreWant(t, got, "7.25", "configured", MatchFull, true)
	if len(got.Lines) != 5 || got.Lines[2].Kind != CostCacheWrite5m || got.Lines[3].Kind != CostCacheWrite1h || got.Lines[4].RateKind != RateSameAsInput {
		t.Fatalf("unexpected lines: %+v", got.Lines)
	}
	split.Input++
	got = p.Estimate("configured", split, at)
	coreWant(t, got, "4.000002", "configured", MatchFull, false)
	if got.Unknown.CacheWrite != 1_000_000 || len(got.Lines) != 4 || got.CacheWriteSplitEstimated {
		t.Fatalf("higher price borrowed lower tier: %+v", got)
	}
	split.CacheWriteSplitKnown, split.CacheWrite5m, split.CacheWrite1h = false, 0, 0
	got = p.Estimate("configured", split, at)
	coreWant(t, got, "21.000002", "configured", MatchFull, false)
	if !got.CacheWriteSplitEstimated || got.Unknown.CacheWrite != 0 {
		t.Fatalf("combined write estimate unreported: %+v", got)
	}
	coreAdd(p, "online", TierOpenRouter, PriceRates{Input: coreRate(t, "2")})
	got = p.Estimate("online", model.TokenCounts{Input: 1_000_000, CacheWrite: 1, CacheRead: 1}, at)
	coreWant(t, got, "2", "online", MatchFull, false)
	if !got.CachePriceZeroEstimated || got.Unknown.CacheRead != 0 || got.Lines[2].RateKind != RateAssumedZero {
		t.Fatalf("online missing cache rate was conflated with actual price: %+v", got)
	}
	coreAdd(p, "unknown", TierExternal, PriceRates{Input: coreRate(t, "2")})
	if p.EstimateForAgent(model.DeepSeekHarness, "unknown", model.TokenCounts{Input: 1}, at) != nil || p.EstimateForAgent(model.AntigravityCLI, " UnKnOwN ", model.TokenCounts{Input: 1}, at) != nil ||
		p.EstimateForAgent(model.Codex, " UnKnOwN ", model.TokenCounts{Input: 1}, at) == nil {
		t.Fatal("agent-specific unknown sentinel widened or narrowed")
	}
	coreAdd(p, "unKnown", TierExternal, PriceRates{Input: coreRate(t, "2")})
	if p.EstimateForAgent(model.AntigravityCLI, "unKnown", model.TokenCounts{Input: 1}, at) == nil {
		t.Fatal("Unicode fold mistakenly treated a genuine model ID as the ASCII placeholder")
	}
}

func TestPricingCoreWeekdayFoldingIsASCIIOnly(t *testing.T) {
	if got, err := normalizeWeekday(" FrIdAy "); err != nil || got != "fri" {
		t.Fatalf("ASCII weekday = %q, %v", got, err)
	}
	if _, err := normalizeWeekday("FRİ"); err == nil {
		t.Fatal("Unicode dotted capital I must not match the ASCII weekday")
	}
}

func TestPricingCoreBoundedOverflowAndRateWire(t *testing.T) {
	p := New()
	coreAdd(p, "bounded", TierExternal, PriceRates{Input: coreRate(t, "9e1000"), Output: coreRate(t, "2")})
	got := p.Estimate("bounded", model.TokenCounts{Input: math.MaxUint64, Output: 1_000_000}, time.Unix(0, 0))
	coreWant(t, got, "2", "bounded", MatchFull, false)
	if got.Unknown.Input != math.MaxUint64 || !got.Lines[0].Overflow || got.Lines[0].Priced || !got.CoversUsedTokens(model.TokenCounts{Input: math.MaxUint64, Output: 1_000_000}) {
		t.Fatalf("overflow wrapped or hid priced output: %+v", got)
	}
	for _, tt := range []struct{ raw, want string }{
		{"null", "null"},
		{"0.1234567890123456789", "\"0.1234567890123456789\""},
		{"\"0.1234567890123456789\"", "\"0.1234567890123456789\""},
		{"\"same_as_input\"", "\"same_as_input\""},
	} {
		var spec RateSpec
		if err := json.Unmarshal([]byte(tt.raw), &spec); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(spec)
		if err != nil || string(got) != tt.want {
			t.Fatalf("stored rate %s marshaled %s, %v want %s", tt.raw, got, err, tt.want)
		}
	}
}

func TestPricingCoreAnthropicTiersRequireExactChannelSelfProof(t *testing.T) {
	input := coreRate(t, "0.1234567890123456789").Value
	write := coreRate(t, "0.154320986265432098625").Value
	near := coreRate(t, "0.154320986265432098624").Value
	accepted := DeriveAnthropicTiers("anthropic", &input, &write, nil, nil)
	if accepted == nil || accepted.FiveMin.Value.Cmp(write) != 0 || accepted.OneHour.Value.String() != "0.2469135780246913578" {
		t.Fatalf("exact proven Anthropic tariffs were not derived: %+v", accepted)
	}
	if DeriveAnthropicTiers("anthropic", &input, &near, nil, nil) != nil ||
		DeriveAnthropicTiers("other", &input, &write, nil, nil) != nil {
		t.Fatal("near-equal amount or other channel established official tier evidence")
	}
	explicit := DeriveAnthropicTiers("other", &input, &write, nil, &near)
	if explicit == nil || !explicit.FiveMin.IsUnknown() || explicit.OneHour.Value.Cmp(near) != 0 {
		t.Fatalf("single explicitly declared tier was not preserved: %+v", explicit)
	}
}

func TestPricingCoreRetainedBytesCountsAllNestedDecimalCoefficients(t *testing.T) {
	freeze := func(rate RateSpec) *Pricing {
		rates := PriceRates{
			Input: rate, Output: rate, CacheRead: rate, CacheWrite: rate,
			CacheWriteTiers: &CacheWriteTiers{FiveMin: rate, OneHour: rate},
		}
		p := New()
		p.AddEntry(Entry{Display: "pricing/retained", Plan: PricePlan{
			Base: rates, Segments: []PriceSegment{{Prices: rates}},
			Schedules: []PriceSchedule{{Label: coreText("window"), Timezone: coreText("Asia/Shanghai"), Prices: rates,
				Segments: []PriceSegment{{Label: coreText("nested"), Prices: rates}},
				Periods:  []SchedulePeriod{{StartTime: "12:30", EndTime: "13:00", Weekdays: []string{"mon", "fri"}, Prices: rates}},
			}},
		}})
		return p
	}
	inline := coreRate(t, "1")
	big := coreRate(t, "123456789012345678901234567890123456789012345678901234567890123456789")
	without, err := freeze(inline).RetainedBytes()
	if err != nil {
		t.Fatal(err)
	}
	with, err := freeze(big).RetainedBytes()
	if err != nil {
		t.Fatal(err)
	}
	want := 30 * (big.Value.HeapBytes() - inline.Value.HeapBytes())
	if without == 0 || want <= 0 || with-without != want {
		t.Fatalf("retained byte delta = %d, want %d across all 30 prices", with-without, want)
	}
}

func TestPricingCoreCostLineSafeJSONTokens(t *testing.T) {
	for _, tt := range []struct {
		tokens uint64
		wire   string
	}{
		{0, "0"},
		{bigint.MaxSafeJSInt, "9007199254740991"},
		{bigint.MaxSafeJSInt + 1, "\"9007199254740992\""},
		{math.MaxUint64, "\"18446744073709551615\""},
	} {
		line := CostLine{Kind: CostInput, Tokens: tt.tokens, UnitPrice: coreRate(t, "0").direct(), Priced: true, RateKind: RateFixed}
		data, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(data, &obj); err != nil || string(obj["tokens"]) != tt.wire {
			t.Errorf("token wire quantity in %s, want %s (%v)", data, tt.wire, err)
		}
		var roundtrip CostLine
		if err := json.Unmarshal(data, &roundtrip); err != nil || roundtrip.Tokens != tt.tokens ||
			roundtrip.UnitPrice == nil || !roundtrip.UnitPrice.IsZero() || !roundtrip.Priced {
			t.Errorf("token wire roundtrip %+v, %v", roundtrip, err)
		}
	}
	var invalid CostLine
	if err := json.Unmarshal([]byte("{\"kind\":\"input\",\"tokens\":\"18446744073709551616\",\"subtotal\":\"0\",\"priced\":false}"), &invalid); err == nil {
		t.Fatal("overflowing CostLine token quantity was accepted")
	}
}

func TestPricingCoreCoverageStatisticsAndNameEvidenceStaySeparate(t *testing.T) {
	p := New()
	p.coverage = modelid.NewCoverageIdentity([]string{"price/example", "price/unknown"})
	p.stats = modelid.NewStatsGrouping([]modelid.StatsRelation{
		{ID: "openrouter/route/example:free", CanonicalModelID: "actual/example"},
	})
	p.catalog = catalog.FromSnapshots(catalog.Snapshot{Availability: catalog.Available, Entries: []catalog.Entry{
		{ID: "actual/example", Name: "Confirmed Example Display"},
		{ID: "price/unknown", Name: "Valid Model Called Unknown"},
	}}, catalog.Snapshot{})
	if got := p.CanonicalModelIdentity("example"); got != "price/example" {
		t.Fatalf("bare billed/covered identity = %q", got)
	}
	if got := p.CanonicalModelIdentity("route/example:free"); got != "route/example:free" {
		t.Fatalf("stats variant relation polluted coverage: %q", got)
	}
	if got := p.StatsModelKey("route/example:free"); got != "actual/example" {
		t.Fatalf("stats group = %q", got)
	}
	if got := p.StatsAliasesTo("actual/example"); !slices.Equal(got, []string{"openrouter/route/example:free", "route/example:free"}) {
		t.Fatalf("stats aliases = %q", got)
	}
	if got := p.DisplayNameResolutionFor("route/example:free"); got.Name != "Confirmed Example Display" || got.CanonicalID != "actual/example" {
		t.Fatalf("display did not use confirmed stats base: %+v", got)
	}
	if got, ok := p.DisplayNameForAgent(model.AntigravityCLI, " UNKNOWN "); ok || got != "" {
		t.Fatalf("Antigravity placeholder received name %q", got)
	}
	if got, ok := p.DisplayNameForAgent(model.Codex, " UNKNOWN "); !ok || got != "Valid Model Called Unknown" {
		t.Fatalf("other agent could not use valid model name: %q, %t", got, ok)
	}
	if got := New().DisplayNameResolutionFor("claude-opus-5-5"); got.Name != "Claude Opus 5.5" {
		t.Fatalf("offline display catalog resolution = %+v", got)
	}
}

func TestPricingCoreResolvableRateStatusMatchesSourcePricePaths(t *testing.T) {
	p := New()
	zero := coreRate(t, "0")
	coreAdd(p, "models-dev/available", TierModelsDev, PriceRates{Input: zero})
	coreAdd(p, "models-dev/missing", TierModelsDev, PriceRates{})
	coreAdd(p, "openrouter/invalid-link", TierOpenRouter, PriceRates{CacheRead: RateSpec{Kind: RateSameAsInput}})
	coreAdd(p, "external/write-tiers-only", TierExternal, PriceRates{CacheWriteTiers: &CacheWriteTiers{FiveMin: zero}})
	p.AddEntry(Entry{Display: "external/evening", Tier: TierExternal, Plan: PricePlan{Schedules: []PriceSchedule{
		{Periods: []SchedulePeriod{{StartTime: "18:00", EndTime: "20:00", Prices: PriceRates{Output: zero}}}},
	}}})
	p.AddEntry(Entry{Display: "openrouter/segment", Tier: TierOpenRouter, Plan: PricePlan{Segments: []PriceSegment{
		{MinTokens: 123, Prices: PriceRates{CacheRead: zero}},
	}}})
	for raw, want := range map[string]bool{
		"available": true, "available:thinking": true, "missing": false, "invalid-link": false,
		"write-tiers-only": false, "evening": true, "segment": true, "unlisted": false,
	} {
		if got := p.HasResolvableRates(raw); got != want {
			t.Errorf("resolvable rate for %q = %t, want %t", raw, got, want)
		}
	}
	if p.ModelsDevResolvableCount() != 1 || p.OpenRouterResolvableCount() != 1 || p.ExternalResolvableCount() != 1 {
		t.Errorf("resolvable count models.dev=%d OpenRouter=%d external=%d", p.ModelsDevResolvableCount(), p.OpenRouterResolvableCount(), p.ExternalResolvableCount())
	}
}
