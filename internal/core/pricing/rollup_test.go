package pricing

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestRollupFallbackScenarioCapCheckedBeforeMultiplication(t *testing.T) {
	for _, tt := range []struct {
		dims []int
		n    int
		ok   bool
	}{
		{nil, 1, true}, {[]int{1, 1, 1}, 1, true}, {[]int{64}, 64, true},
		{[]int{2, 2, 2, 2, 2, 2}, 64, true}, {[]int{3, 7, 3}, 63, true},
		{[]int{65}, 0, false}, {[]int{5, 13}, 0, false},
		{slices.Repeat([]int{2}, 64), 0, false}, {[]int{math.MaxInt, math.MaxInt}, 0, false},
		{[]int{0}, 0, false}, {[]int{-2}, 0, false},
	} {
		if n, ok := rollupScenarioCount(tt.dims); n != tt.n || ok != tt.ok {
			t.Errorf("scenario count for %v = %d/%t, want %d/%t", tt.dims, n, ok, tt.n, tt.ok)
		}
	}
}

func TestRollupLPFindsOneThirdVertexExactly(t *testing.T) {
	three, minusOne := decimal.RatFromDecimal(decimal.FromInt64(3)), decimal.RatFromDecimal(decimal.FromInt64(-1))
	one := decimal.RatFromDecimal(decimal.FromInt64(1))
	zero := decimal.BigRat{}
	x, ok := rollupLPMax([][]decimal.BigRat{{three, one}, {minusOne, zero}}, []decimal.BigRat{one})
	if !ok || x.Mul(three).Cmp(one) != 0 || x.IsZero() {
		t.Fatal("LP did not retain the exact nonzero 1/3 vertex")
	}
	if _, ok := rollupLPMax([][]decimal.BigRat{{one, zero}, {minusOne, minusOne}}, []decimal.BigRat{one}); ok {
		t.Fatal("LP reported a feasible point in an infeasible polytope")
	}
}

func TestRollupDominanceGuardsDoNotApproximatePossibleWinners(t *testing.T) {
	d := func(raw string) decimal.Decimal { return rollupTestDecimal(t, raw) }
	zero := decimal.Decimal{}
	tiny := d("1e-14")
	if rollupCouldWin([]decimal.Decimal{tiny, tiny}, [][]decimal.Decimal{{d("3e-14"), zero}, {zero, d("3e-14")}}) {
		t.Fatal("convex combination was rounded away")
	}
	if !rollupCouldWin([]decimal.Decimal{d("1e308"), d("1e-308")}, [][]decimal.Decimal{{d("3e308"), zero}, {zero, d("3e-308")}}) {
		t.Fatal("guard on extreme decimal span did not retain a possible winner")
	}
	near := []decimal.Decimal{d("0.1234567890123456789"), d("1")}
	if rollupCouldWin(near, [][]decimal.Decimal{{d("0.123456789012345679"), d("1")}}) {
		t.Fatal("a 19-digit individual dominance difference was collapsed to a tie")
	}
	// Neither rival dominates individually. In exactly this 4D support,
	// (1/3,2/3) of the first two defeats the candidate.
	own := []decimal.Decimal{d("2"), d("2"), d("2"), d("1")}
	rivals := [][]decimal.Decimal{{d("6"), zero, d("2"), d("1")}, {zero, d("3"), d("2"), d("2")}}
	if rollupCouldWin(own, rivals) {
		t.Fatal("four-dimensional support lost the exact one-third dominance combination")
	}
	// Many identical rivals neither use up the guard nor change feasibility.
	rivals = append(rivals, slices.Repeat(rivals[:1], 15)...)
	if rollupCouldWin(own, rivals) {
		t.Fatal("duplicate rivals exhausted the LP variable budget")
	}
	// Nine genuinely different rivals force the baseline's conservative
	// guard, even though the same convex witness still exists.
	for i := int64(1); i <= 7; i++ {
		rivals = append(rivals, []decimal.Decimal{decimal.FromInt64(i), zero, zero, zero})
	}
	if !rollupCouldWin(own, rivals) {
		t.Fatal("variable guard excluded a possible winner")
	}
}

func rollupTestDecimal(t *testing.T, raw string) decimal.Decimal {
	t.Helper()
	d, err := decimal.ParseInput(raw)
	if err != nil {
		t.Fatalf("decimal %s: %v", raw, err)
	}
	return d
}

func TestRollupFallbackRepresentSimultaneousPeriods(t *testing.T) {
	rate := func(v string) PriceRates { return PriceRates{Input: FixedRate(rollupTestDecimal(t, v))} }
	p := rollupFixture(Entry{Display: "example", Plan: PricePlan{Schedules: []PriceSchedule{
		{Prices: rate("3"), Periods: []SchedulePeriod{{StartTime: "00:00", EndTime: "12:00", Prices: rate("1")}}},
		{Prices: rate("3"), Periods: []SchedulePeriod{{StartTime: "00:00", EndTime: "12:00", Prices: rate("2")}}},
	}}})
	day := rollupTestDay(t, "2026-11-16")
	tokens := model.TokenCounts{Input: 1_000_000}
	for _, tt := range []struct {
		label string
		day   *time.Time
		tz    *time.Location
	}{
		{"known clock", &day, time.UTC}, {"missing day", nil, time.UTC},
		{"missing timezone", &day, nil}, {"missing both", nil, nil},
	} {
		t.Run(tt.label, func(t *testing.T) {
			got := p.EstimateRollup("example", tokens, tt.day, tt.tz)
			assertRollup(t, got, "0", tokens, false)
		})
	}
}

func TestRollupFallbackOneGlobalCapAcrossCandidatesAndSchedules(t *testing.T) {
	r := PriceRates{Input: FixedRate(decimal.FromUint64(1))}
	makePeriods := func(n int) []SchedulePeriod {
		periods := make([]SchedulePeriod, n)
		for i := range periods {
			periods[i] = SchedulePeriod{StartTime: "00:00", EndTime: "12:00", Prices: r}
		}
		return periods
	}
	makeEntry := func(name string, counts ...int) Entry {
		entry := Entry{Display: name, Plan: PricePlan{Base: r}}
		for _, n := range counts {
			entry.Plan.Schedules = append(entry.Plan.Schedules, PriceSchedule{Prices: r, Periods: makePeriods(n)})
		}
		return entry
	}
	tokens := model.TokenCounts{Input: 1_000_000}
	for _, tt := range []struct {
		label   string
		entries []Entry
		pass    bool
	}{
		{"one exactly sixty-four", []Entry{makeEntry("c/m", 63)}, true},
		{"one sixty-five", []Entry{makeEntry("c/m", 64)}, false},
		{"several exactly sixty-four", []Entry{makeEntry("a/m", 1, 1, 1), makeEntry("b/m", 1, 1, 1)}, true},
		{"several exceed shared ceiling", []Entry{makeEntry("a/m", 1, 1, 1), makeEntry("b/m", 1, 1, 1, 1)}, false},
		{"two to sixty-four", []Entry{makeEntry("a/m", slices.Repeat([]int{1}, 32)...), makeEntry("b/m", slices.Repeat([]int{1}, 32)...)}, false},
	} {
		t.Run(tt.label, func(t *testing.T) {
			got := rollupFixture(tt.entries...).EstimateRollup("m", tokens, nil, nil)
			if tt.pass {
				assertRollup(t, got, "1", model.TokenCounts{}, true)
			} else {
				assertRollup(t, got, "0", tokens, false)
			}
		})
	}
}

func TestRollupTemporalProofsRespectSourceTimezoneAndDST(t *testing.T) {
	tokens := model.TokenCounts{Input: 1_000_000}
	for _, tt := range []struct {
		name, day, sourceZone, ruleZone, weekday, start, end string
		priced                                               bool
	}{
		{"R6 window before source date", "2026-11-16", "UTC", "Asia/Shanghai", "mon", "00:00", "01:00", true},
		{"R6 Tuesday inside Monday UTC", "2026-11-16", "UTC", "Asia/Shanghai", "tue", "00:00", "01:00", false},
		{"R7 only second fold inside", "2026-11-01", "America/Guatemala", "America/New_York", "sun", "01:30", "01:45", false},
		{"R7 window resumes after forward jump", "2026-03-08", "America/Guatemala", "America/New_York", "sun", "02:30", "03:30", false},
		{"R8 transition cuts pre-jump period", "2026-03-08", "America/New_York", "America/New_York", "sun", "01:45", "02:30", false},
		{"R8 window entirely inside non-existent gap", "2026-03-08", "America/New_York", "America/New_York", "sun", "02:10", "02:20", true},
		{"invalid weekday not silently default", "2026-03-08", "America/New_York", "America/New_York", "mon", "01:45", "02:30", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tt.sourceZone)
			if err != nil {
				t.Fatal(err)
			}
			base := PriceRates{Input: FixedRate(decimal.FromUint64(1))}
			period := SchedulePeriod{
				StartTime: tt.start, EndTime: tt.end, Weekdays: []string{tt.weekday},
				Prices: PriceRates{Input: FixedRate(decimal.FromUint64(10))},
			}
			p := rollupFixture(Entry{Display: "test", Plan: PricePlan{Base: base, Schedules: []PriceSchedule{{Timezone: &tt.ruleZone, Periods: []SchedulePeriod{period}}}}})
			day := rollupTestDay(t, tt.day)
			got := p.EstimateRollup("test", tokens, &day, loc)
			if tt.priced {
				assertRollup(t, got, "1", model.TokenCounts{}, true)
			} else {
				assertRollup(t, got, "0", tokens, false)
			}
		})
	}
}

func TestRollupFullPoolsPreserveOnlySupportProofs(t *testing.T) {
	r := func(n uint64) RateSpec { return FixedRate(decimal.FromUint64(n)) }
	m := uint64(1_000_000)
	for _, tt := range []struct {
		name     string
		rates    []PriceRates
		tokens   model.TokenCounts
		unknown  model.TokenCounts
		cost     string
		complete bool
	}{
		{"R9 and R10 crossing candidates", []PriceRates{{Input: r(3), Output: r(1)}, {Input: r(1), Output: r(3)}},
			model.TokenCounts{Input: m, Output: m}, model.TokenCounts{Input: m, Output: m}, "0", false},
		{"R9 and R10 dominant candidate", []PriceRates{{Input: r(3), Output: r(3)}, {Input: r(1), Output: r(1)}},
			model.TokenCounts{Input: m, Output: m}, model.TokenCounts{}, "6", true},
		{"R7 R9 R10 crossing shared cache", []PriceRates{{Input: r(3), Output: r(1), CacheRead: r(1)}, {Input: r(1), Output: r(3), CacheRead: r(1)}},
			model.TokenCounts{Input: m, Output: m, CacheRead: m}, model.TokenCounts{Input: m, Output: m}, "1", false},
		{"R8 complete for actual support only", []PriceRates{{Output: r(1), CacheRead: r(1)}, {Output: r(3)}},
			model.TokenCounts{Output: m, CacheRead: m}, model.TokenCounts{Output: m}, "1", false},
		{"R7 and R9 single partial preserve input", []PriceRates{{Input: r(3)}},
			model.TokenCounts{Input: m, Output: m}, model.TokenCounts{Output: m}, "3", false},
		{"R9 R10 crossing partial cannot prove either", []PriceRates{{Input: r(3)}, {Output: r(3)}},
			model.TokenCounts{Input: m, Output: m}, model.TokenCounts{Input: m, Output: m}, "0", false},
		{"R10 all four including common read and write", []PriceRates{{Input: r(3), Output: r(1), CacheRead: r(1), CacheWrite: r(2)}, {Input: r(1), Output: r(3), CacheRead: r(1), CacheWrite: r(2)}},
			model.TokenCounts{Input: m, Output: m, CacheRead: m, CacheWrite: m}, model.TokenCounts{Input: m, Output: m}, "3", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			day := rollupTestDay(t, "2026-11-16")
			for i := range 2 {
				entries := make([]Entry, len(tt.rates))
				for j, rates := range tt.rates {
					entries[j] = Entry{Display: string(rune('a'+j)) + "/test", Plan: PricePlan{Base: rates}}
				}
				if i == 1 {
					slices.Reverse(entries)
				}
				got := rollupFixture(entries...).EstimateRollup("test", tt.tokens, &day, time.UTC)
				assertRollup(t, got, tt.cost, tt.unknown, tt.complete)
			}
		})
	}
}

func TestRollupProofPreservesAssumedZeroAndSplitFlags(t *testing.T) {
	r := func(n uint64) RateSpec { return FixedRate(decimal.FromUint64(n)) }
	tiers := &CacheWriteTiers{FiveMin: r(3), OneHour: r(6)}
	external := func(name string, rates PriceRates) Entry {
		return Entry{Display: "external/" + name, Plan: PricePlan{Base: rates}}
	}
	online := func(name string, rates PriceRates) Entry {
		return Entry{Display: "provider/" + name, Tier: TierOpenRouter, Plan: PricePlan{Base: rates}}
	}
	m := uint64(1_000_000)
	for _, tt := range []struct {
		name        string
		entries     []Entry
		token       model.TokenCounts
		cost        string
		complete    bool
		assumedZero bool
		split       bool
	}{
		{"split estimate cannot win against a complete rate", []Entry{external("sub", PriceRates{CacheWrite: r(3), CacheWriteTiers: tiers}), {Display: "other/sub", Plan: PricePlan{Base: PriceRates{CacheWrite: r(1)}}}},
			model.TokenCounts{CacheWrite: m}, "1", true, false, false},
		{"single split estimate preserves amount and caveat", []Entry{external("sub", PriceRates{CacheWrite: r(3), CacheWriteTiers: tiers})},
			model.TokenCounts{CacheWrite: m}, "3", false, false, true},
		{"explicit zero is an actual price", []Entry{external("sub", PriceRates{CacheRead: r(0)})},
			model.TokenCounts{CacheRead: m}, "0", true, false, false},
		{"only implicit zero still has caveat", []Entry{online("sub", PriceRates{})},
			model.TokenCounts{CacheRead: m}, "0", false, true, false},
		{"equal amount but mixed zero evidence", []Entry{external("sub", PriceRates{CacheRead: r(0), CacheWrite: r(1), CacheWriteTiers: tiers}), online("sub", PriceRates{CacheWrite: r(2)})},
			model.TokenCounts{CacheRead: m, CacheWrite: m}, "2", false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			day := rollupTestDay(t, "2026-11-16")
			got := rollupFixture(tt.entries...).EstimateRollup("sub", tt.token, &day, time.UTC)
			assertRollup(t, got, tt.cost, model.TokenCounts{}, tt.complete)
			if got.CachePriceZeroEstimated != tt.assumedZero || got.CacheWriteSplitEstimated != tt.split {
				t.Fatalf("estimate caveats = zero:%t split:%t; want %t %t", got.CachePriceZeroEstimated, got.CacheWriteSplitEstimated, tt.assumedZero, tt.split)
			}
		})
	}
}

func TestRollupSegmentsAndAdjacentDecimalsDoNotGuess(t *testing.T) {
	d := func(v string) RateSpec { return FixedRate(rollupTestDecimal(t, v)) }
	day := rollupTestDay(t, "2026-11-16")
	lo, hi := uint64(1_000_000), uint64(2_000_000)
	p := rollupFixture(Entry{Display: "seg", Plan: PricePlan{
		Base:     PriceRates{Input: d("1"), CacheRead: d("1")},
		Segments: []PriceSegment{{MinTokens: lo, MaxTokens: &hi, Prices: PriceRates{Input: d("5")}}},
	}})
	assertRollup(t, p.EstimateRollup("seg", model.TokenCounts{Input: 500_000}, &day, time.UTC), "0.5", model.TokenCounts{}, true)
	tokens := model.TokenCounts{Input: 500_000, CacheRead: 1_000_000}
	assertRollup(t, p.EstimateRollup("seg", tokens, &day, time.UTC), "1", model.TokenCounts{Input: 500_000}, false)
	for _, tt := range []struct {
		last, cost string
		complete   bool
	}{
		{"0.12345678901234567890", "0.1234567890123456789", true},
		{"0.123456789012345679", "0", false},
	} {
		p := rollupFixture(Entry{Display: "exact", Plan: PricePlan{
			Base:      PriceRates{Input: d("0.1234567890123456789")},
			Schedules: []PriceSchedule{{Periods: []SchedulePeriod{{StartTime: "00:00", EndTime: "12:00", Prices: PriceRates{Input: d(tt.last)}}}}},
		}})
		tokens := model.TokenCounts{Input: 1_000_000}
		var unknown model.TokenCounts
		if !tt.complete {
			unknown = tokens
		}
		assertRollup(t, p.EstimateRollup("exact", tokens, &day, time.UTC), tt.cost, unknown, tt.complete)
	}
}

func rollupTestDay(t *testing.T, raw string) time.Time {
	t.Helper()
	day, err := time.Parse("2006-01-02", raw)
	if err != nil {
		t.Fatal(err)
	}
	return day
}

func rollupFixture(entries ...Entry) *Pricing {
	p := New()
	for _, entry := range entries {
		p.AddEntry(entry)
	}
	return p
}

func assertRollup(t *testing.T, got *CostEstimate, cost string, unknown model.TokenCounts, complete bool) {
	t.Helper()
	if got == nil || got.Cost.Cmp(rollupTestDecimal(t, cost)) != 0 || got.Unknown != unknown || got.Complete != complete ||
		got.Matched == nil || got.Matched.RequestAt != nil || got.Matched.CandidateCount == 0 {
		t.Fatalf("estimate %+v, want cost %s, unknown %+v, complete %t and replay metadata", got, cost, unknown, complete)
	}
}
