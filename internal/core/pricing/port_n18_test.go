package pricing

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func portLoadN18(t *testing.T, body string) *Pricing {
	t.Helper()
	file := filepath.Join(testutil.RecycledTempDir(t), "pricing.toml")
	portWritePriceFile(t, file, body)
	result := Load(SourcePaths{External: file})
	if len(result.Warnings()) != 0 {
		t.Fatalf("fixture price diagnostic: %v", result.Warnings())
	}
	return result.Pricing
}

func portSplitN18(five, one uint64) model.TokenCounts {
	return model.TokenCounts{CacheWrite: five + one, CacheWrite5m: five, CacheWrite1h: one, CacheWriteSplitKnown: true}
}

const n18QuoteA = "[[model]]\nprefix='chan-a/tiered'\ninput=3.0\noutput=15.0\n"
const n18QuoteB = "[[model]]\nprefix='chan-b/tiered'\ninput=3.0\noutput=15.0\n"
const n18TierSuffix = "cache_write_5m=3.75\ncache_write_1h=6.0\n"

// n18_cache_tier_pricing.rs:817,990,1580. Disclose why the losing
// candidate is incomplete, while choosing the highest complete request cost.
func TestPortN18MultiCandidateExclusionDistinguishesMissingEvidence(t *testing.T) {
	at := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, toml, cost, winner string
		used                     model.TokenCounts
		gap                      string
	}{
		{"candidate_lacks_tiers", n18QuoteA + "cache_write=3.75\n" + n18TierSuffix + n18QuoteB + "cache_write=9.0\n",
			"5.1", "chan-a/tiered", portSplitN18(400_000, 600_000), "缺少价格"},
		{"event_lacks_split", n18QuoteA + "cache_write=3.75\n" + n18QuoteB + "cache_write=3.75\n" + n18TierSuffix,
			"7.5", "chan-a/tiered", model.TokenCounts{CacheWrite: 2_000_000}, "事件缺少 5 分钟/1 小时写入分项"},
		{"neither_candidate_has_ever_declared_tiers", n18QuoteA + "cache_write=2.0\n[[model.segment]]\nlabel='>200K'\nmin_tokens=200_000\ninput=6\ncache_write=9\n" + n18QuoteB + "cache_write=1\n",
			"18", "chan-a/tiered", model.TokenCounts{CacheWrite: 2_000_000}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			est := portLoadN18(t, tc.toml).Estimate("chan-a/tiered", tc.used, at)
			coreWant(t, est, tc.cost, tc.winner, MatchFull, true)
			m := est.Matched
			if m.CandidateCount != 2 || m.Reason != "highest_complete_cost" || est.CacheWriteSplitEstimated {
				t.Fatalf("winner metadata=%+v estimate=%+v", m, est)
			}
			if tc.gap == "" {
				if m.IncompleteCandidatesExcluded != 0 || est.ExcludedCandidateWarning != nil || m.CompleteCandidateCount != 2 {
					t.Fatalf("legacy never-tiered candidates invented a gap: %+v / %+v", m, est)
				}
			} else if m.IncompleteCandidatesExcluded != 1 || m.CompleteCandidateCount != 1 || est.ExcludedCandidateWarning == nil ||
				!strings.Contains(*est.ExcludedCandidateWarning, tc.gap) ||
				(tc.name == "event_lacks_split" && strings.Contains(*est.ExcludedCandidateWarning, "缺少价格")) {
				t.Fatalf("incorrect candidate evidence warning: %+v / %+v", m, est)
			}
		})
	}
}

func portN18ReplaceCachedRate(t *testing.T, p *Pricing, set func(*PriceRates)) *Pricing {
	t.Helper()
	// Keep load and restoration independent as in the Rust rollover witness.
	index := p.toIndex("synthetic", "2026-07-17T08:00:00Z", nil)
	if len(index.Entries) != 1 || index.Entries[0].Plan == nil {
		t.Fatal("expected one indexed plan")
	}
	set(&index.Entries[0].Plan.Base)
	file := filepath.Join(testutil.RecycledTempDir(t), "pricing-index.json")
	if err := SaveIndex(file, index); err != nil {
		t.Fatal(err)
	}
	restored, err := LoadIndex(file)
	if err != nil || restored == nil {
		t.Fatalf("read exact fixture index: %v", err)
	}
	out, why := checkedPricingIndex(restored)
	if out == nil {
		t.Fatalf("valid input price dismissed instead of testing request bounds: %s", why)
	}
	return out
}

// n18_cache_tier_pricing.rs:1041,1294,1321,1356. Valid exact input prices
// may overflow only when used; this must not swallow tokens or claim an estimate.
func TestPortN18ExactOverflowAndUnknownSplitEvidence(t *testing.T) {
	at := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
	prefix := "[[model]]\nprefix='m'\ninput=3.0\noutput=15.0\n"
	combined := model.TokenCounts{CacheWrite: 2_000_000}
	for _, tc := range []struct {
		name, extra string
		estimated   bool
		unknown     uint64
	}{
		{"missing_merged_price", n18TierSuffix, false, 2_000_000},
		{"explicit_zero_merged_price", "cache_write=0.0\ncache_write_5m=0.0\ncache_write_1h=6.0\n", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			est := portLoadN18(t, prefix+tc.extra).Estimate("m", combined, at)
			coreWant(t, est, "0", "m", MatchFull, false)
			if est.CacheWriteSplitEstimated != tc.estimated || est.Unknown.CacheWrite != tc.unknown {
				t.Fatalf("split evidence for %s: %+v", tc.name, est)
			}
		})
	}
	merged := portLoadN18(t, prefix+"cache_write=1e308\n"+n18TierSuffix)
	finite := merged.Estimate("m", combined, at)
	if finite == nil || finite.Complete || !finite.CacheWriteSplitEstimated ||
		finite.Unknown.CacheWrite != 0 || finite.Cost.Cmp(coreRate(t, "2e308").Value) != 0 {
		t.Fatalf("representable merged quote %+v", finite)
	}
	merged = portN18ReplaceCachedRate(t, merged, func(r *PriceRates) { r.CacheWrite = coreRate(t, "5e1000") })
	over := merged.Estimate("m", combined, at)
	coreWant(t, over, "0", "m", MatchFull, false)
	if over.Unknown.CacheWrite != 2_000_000 || over.CacheWriteSplitEstimated {
		t.Fatalf("overflow treated as a quote: %+v", over)
	}
	split := portLoadN18(t, prefix+"cache_write=3.75\ncache_write_5m=1e308\n")
	used := portSplitN18(2_000_000, 1_000_000)
	finite = split.Estimate("m", used, at)
	if finite == nil || finite.Complete || finite.Unknown.CacheWrite != 1_000_000 ||
		finite.Cost.Cmp(coreRate(t, "2e308").Value) != 0 {
		t.Fatalf("real representable split: %+v", finite)
	}
	split = portN18ReplaceCachedRate(t, split, func(r *PriceRates) { r.CacheWriteTiers.FiveMin = coreRate(t, "5e1000") })
	over = split.Estimate("m", used, at)
	coreWant(t, over, "0", "m", MatchFull, false)
	if over.Unknown.CacheWrite != 3_000_000 || over.CacheWriteSplitEstimated {
		t.Fatalf("did not accumulate overflow and missing tier: %+v", over)
	}
	lines := map[CostLineKind]CostLine{}
	for _, ln := range over.Lines {
		lines[ln.Kind] = ln
	}
	w5, w1 := lines[CostCacheWrite5m], lines[CostCacheWrite1h]
	if !w5.Overflow || w5.Priced || w5.Tokens != 2_000_000 || w1.Priced || w1.Overflow || w1.UnitPrice != nil || w1.Tokens != 1_000_000 {
		t.Fatalf("overflow/missing line identity was lost: %+v / %+v", w5, w1)
	}
}

// Covers all five v0.11 cases from openrouter_cache_tier_pricing.rs. Run the
// actual old snapshot decoder and candidate grouping, not constructed rates.
func TestPortOpenRouterCacheTierWitnesses(t *testing.T) {
	const fable = `{"id":"anthropic/claude-fable-5.2","name":"Anthropic: Claude Fable 5.2","prompt":8e-06,"completion":4e-05,"cache_read":2e-07,"cache_write":1e-05}`
	const noTier = `{"id":"acme/claude-fable-5.2","name":null,"prompt":8e-06,"completion":4e-05,"cache_read":2e-07,"cache_write":9e-06},{"id":"anthropic/claude-fable-5.1","name":null,"prompt":1e-05,"completion":5e-05,"cache_read":2.5e-07,"cache_write":1.25e-05}`
	const free = `{"id":"anthropic/free-write-model","name":null,"prompt":8e-06,"completion":4e-05,"cache_read":0,"cache_write":1e-05},{"id":"anthropic/partial-tiers-model","name":null,"prompt":8e-06,"completion":4e-05,"cache_read":2e-07,"cache_write":1e-05}`
	const missing = `{"id":"anthropic/no-cache-model","name":null,"prompt":8e-06,"completion":4e-05}`
	at := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, row, raw, winning, cost string
		used                          model.TokenCounts
		complete                      bool
		lines                         map[CostLineKind]string
		forbid5                       bool
		zeroAssumed                   bool
	}{
		{"official", fable, "claude-fable-5.2", "anthropic/claude-fable-5.2", "26", portSplitN18(1_000_000, 1_000_000), true, map[CostLineKind]string{CostCacheWrite5m: "10", CostCacheWrite1h: "16"}, false, false},
		{"official_all_buckets", fable, "claude-fable-5.2", "anthropic/claude-fable-5.2", "74.2",
			model.TokenCounts{Input: 1_000_000, Output: 1_000_000, CacheWrite: 2_000_000, CacheRead: 1_000_000, CacheWrite5m: 1_000_000, CacheWrite1h: 1_000_000, CacheWriteSplitKnown: true},
			true, map[CostLineKind]string{CostCacheWrite5m: "10", CostCacheWrite1h: "16", CostCacheRead: "0.2"}, false, false},
		{"equivalent_spelling", fable, "claude-fable-5-2", "anthropic/claude-fable-5.2", "26", portSplitN18(1_000_000, 1_000_000), true, nil, false, false},
		{"nonofficial_does_not_infer_or_borrow", noTier, "claude-fable-5.2", "acme/claude-fable-5.2", "",
			model.TokenCounts{CacheWrite: 2_000_000, CacheWriteSplitKnown: true}, false, nil, true, false},
		{"official_preserves_free_read", free, "free-write-model", "anthropic/free-write-model", "26",
			model.TokenCounts{CacheWrite: 2_000_000, CacheRead: 500_000, CacheWrite5m: 1_000_000, CacheWrite1h: 1_000_000, CacheWriteSplitKnown: true},
			true, map[CostLineKind]string{CostCacheRead: "0", CostCacheWrite5m: "10", CostCacheWrite1h: "16"}, false, false},
		{"missing_cache_price_is_assumed_zero", missing, "no-cache-model", "anthropic/no-cache-model", "48",
			model.TokenCounts{Input: 1_000_000, Output: 1_000_000, CacheWrite: 1_000_000, CacheRead: 500_000, CacheWriteSplitKnown: true},
			false, nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(testutil.RecycledTempDir(t), "pricing-openrouter.json")
			const head = `{"synced_at":"t","entries":[`
			portWritePriceFile(t, path, head+tc.row+"]}")
			prices := Load(SourcePaths{OpenRouter: path})
			if len(prices.Warnings()) != 0 {
				t.Fatalf("load diagnostics: %v", prices.Warnings())
			}
			q := prices.Pricing.Estimate(tc.raw, tc.used, at)
			if tc.cost != "" {
				coreWant(t, q, tc.cost, tc.winning, MatchFull, tc.complete)
			}
			if q == nil || q.Matched == nil || q.Matched.RawKey != tc.winning || q.CacheWriteSplitEstimated || q.CachePriceZeroEstimated != tc.zeroAssumed {
				t.Fatalf("invalid OpenRouter estimate evidence: %+v", q)
			}
			byKind := map[CostLineKind]CostLine{}
			for _, l := range q.Lines {
				byKind[l.Kind] = l
			}
			if tc.forbid5 {
				if _, exists := byKind[CostCacheWrite5m]; exists {
					t.Fatal("invented split tariff for unsupported quote")
				}
			}
			for kind, s := range tc.lines {
				l := byKind[kind]
				if l.UnitPrice == nil || l.UnitPrice.String() != s || l.RateKind != RateFixed || !l.Priced {
					t.Fatalf("expected exact explicit rate %s for %s, got %+v", s, kind, l)
				}
				if s == "0" && !l.Subtotal.IsZero() {
					t.Fatalf("explicit free rate billed money: %+v", l)
				}
				if kind == CostCacheWrite5m || kind == CostCacheWrite1h {
					if l.Tokens != 1_000_000 || l.Subtotal.String() != s {
						t.Fatalf("split contribution incorrect: %+v", l)
					}
				}
			}
			if tc.zeroAssumed && (q.Unknown.CacheWrite != 0 || q.Unknown.CacheRead != 0 ||
				byKind[CostCacheRead].RateKind != RateAssumedZero || byKind[CostCacheWrite].RateKind != RateAssumedZero) {
				t.Fatal("assumed price was counted as unknown or explicit free")
			}
		})
	}
}

// Covers the six assumed_zero_cache_pricing.rs cases through real snapshot
// sources. The same zero subtotal is priced, estimated, or unknown depending
// on evidence, not merely the expected monetary value.
func TestPortAssumedZeroCachePricingSourcesAndBoundaries(t *testing.T) {
	const mdRows = `{"v":3,"synced_at":"t","entries":[{"id":"prov/no-cache-model","name":null,"input":1.0,"output":2.0},{"id":"prov/free-cache-model","name":null,"input":1.0,"output":2.0,"cache_read":0,"cache_write":0},{"id":"prov/full-model","name":null,"input":1.0,"output":2.0,"cache_read":0.5,"cache_write":6.25},{"id":"full/both-model","name":null,"input":1.0,"output":2.0,"cache_read":0.5,"cache_write":6.25},{"id":"cheap/both-model","name":null,"input":0.1,"output":0.2},{"id":"cheap/partial-model","name":null,"input":0.1,"output":0.2},{"id":"prov/no-input-model","name":null,"output":2.0,"cache_read":0.5,"cache_write":6.25},{"id":"prov/no-output-model","name":null,"input":1.0,"cache_read":0.5,"cache_write":6.25}]}`
	const ext = "[[model]]\nprefix='ext-model'\ninput=1.0\noutput=2.0\n"
	root := testutil.RecycledTempDir(t)
	paths := SourcePaths{External: filepath.Join(root, "pricing.toml"), ModelsDev: filepath.Join(root, "pricing-modelsdev.json")}
	portWritePriceFile(t, paths.External, ext)
	portWritePriceFile(t, paths.ModelsDev, mdRows)
	out := Load(paths)
	if len(out.Warnings()) != 0 {
		t.Fatalf("valid missing cache rates are not a source warning: %v", out.Warnings())
	}
	p := out.Pricing
	at := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	used := model.TokenCounts{Input: 1_000_000, Output: 1_000_000, CacheWrite: 1_000_000, CacheRead: 500_000}
	for _, tc := range []struct {
		raw, display, cost, write, read string
		complete                        bool
		kind                            RateKind
		unknown                         model.TokenCounts
	}{
		{"no-cache-model", "prov/no-cache-model", "3", "0", "0", false, RateAssumedZero, model.TokenCounts{}},
		{"free-cache-model", "prov/free-cache-model", "3", "0", "0", true, RateFixed, model.TokenCounts{}},
		{"full-model", "prov/full-model", "9.5", "6.25", "0.5", true, RateFixed, model.TokenCounts{}},
		{"cheap/partial-model", "cheap/partial-model", "0.3", "0", "0", false, RateAssumedZero, model.TokenCounts{}},
		{"both-model", "full/both-model", "9.5", "6.25", "0.5", true, RateFixed, model.TokenCounts{}},
		{"no-input-model", "prov/no-input-model", "8.5", "6.25", "0.5", false, RateFixed, model.TokenCounts{Input: 1_000_000}},
		{"no-output-model", "prov/no-output-model", "7.5", "6.25", "0.5", false, RateFixed, model.TokenCounts{Output: 1_000_000}},
		{"ext-model", "ext-model", "3", "", "", false, RateUnknown, model.TokenCounts{CacheWrite: 1_000_000, CacheRead: 500_000}},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			q := p.Estimate(tc.raw, used, at)
			coreWant(t, q, tc.cost, tc.display, MatchFull, tc.complete)
			if q.Unknown != tc.unknown || q.CacheWriteSplitEstimated || q.CachePriceZeroEstimated != (tc.kind == RateAssumedZero) {
				t.Fatalf("estimate flags/buckets: %+v", q)
			}
			for _, line := range q.Lines {
				rate := tc.write
				switch line.Kind {
				case CostCacheWrite:
				case CostCacheRead:
					rate = tc.read
				default:
					continue
				}
				got := ""
				if line.UnitPrice != nil {
					got = line.UnitPrice.String()
				}
				if line.Priced != (tc.kind != RateUnknown) || line.RateKind != tc.kind || got != rate || (rate == "0" && !line.Subtotal.IsZero()) {
					t.Fatalf("cache line=%+v want exact rate %q kind %s", line, rate, tc.kind)
				}
			}
			if tc.raw == "both-model" && (q.Matched.Reason != "highest_complete_cost" || q.Matched.CandidateCount != 2 ||
				q.Matched.IncompleteCandidatesExcluded != 1) {
				t.Fatalf("assumed-zero candidate was not excluded in favor of complete quote: %+v", q.Matched)
			}
		})
	}
	if p.Estimate("totally-unknown", model.TokenCounts{Input: 1, Output: 1, CacheWrite: 1, CacheRead: 1}, at) != nil {
		t.Fatal("missing model candidate must remain unknown, not an estimated zero")
	}
}

const portN18Base = "[[model]]\nprefix='m'\ninput=3.0\noutput=15.0\n"
const portN18Peak = "[[model.schedule]]\nlabel='peak'\ntimezone='UTC'\n"
const portN18Write9 = "cache_write=9.0\n"
const portN18ActivePeriod = "[[model.schedule.period]]\nstart_time='00:00'\nend_time='23:59'\n"
const portN18Segment200 = "[[model.segment]]\nmin_tokens=200_000\nlabel='>200K'\ninput=6.0\n"

// n18_cache_tier_pricing.rs:1104,1142,1388,1440,1476,1513,1540,1625,1659,
// 1718,1761. Same merged rate, distinct declared/blocked/never-evidenced paths.
func TestPortN18LayeredTierEvidenceReachesOnlyCurrentRule(t *testing.T) {
	at := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
	const tenTiers = "cache_write_5m=7.5\ncache_write_1h=12.0\n"
	const mergedLow = "cache_write=2.0\n"
	const baseMerged = "cache_write=3.75\n"
	known := portSplitN18(1_000_000, 1_000_000)
	unknown := model.TokenCounts{CacheWrite: 2_000_000}
	for _, tc := range []struct {
		name, source string
	}{
		{"schedule_only_tier_amounts", portN18Base + baseMerged + n18TierSuffix + portN18Peak + tenTiers},
		{"matching_schedule_tier_only_segment", portN18Base + baseMerged + n18TierSuffix + portN18Peak + "[[model.schedule.segment]]\nmin_tokens=0\n" + tenTiers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := portLoadN18(t, tc.source).Estimate("m", known, at)
			coreWant(t, q, "19.5", "m", MatchFull, true)
			if q.Matched.ScheduleLabel == nil || *q.Matched.ScheduleLabel != "peak" || q.CacheWriteSplitEstimated || q.Unknown.CacheWrite != 0 {
				t.Fatalf("recognized active tier-only schedule lost selection: %+v", q)
			}
		})
	}
	for _, tc := range []struct {
		name, source string
		estimated    bool
	}{
		{"period_blocks_schedule_and_base_tiers", portN18Base + baseMerged + n18TierSuffix + portN18Peak + n18TierSuffix + portN18ActivePeriod + portN18Write9, true},
		{"period_blocks_schedule_tiers_with_untiered_base", portN18Base + mergedLow + portN18Peak + n18TierSuffix + portN18ActivePeriod + portN18Write9, true},
		{"schedule_blocks_base_tiers", portN18Base + baseMerged + n18TierSuffix + portN18Peak + portN18Write9, true},
		{"segment_blocks_base_tiers", portN18Base + baseMerged + n18TierSuffix + portN18Segment200 + portN18Write9, true},
		{"no_tier_anywhere_no_override", portN18Base + portN18Write9, false},
		{"never_declared_tier_in_merged_segment", portN18Base + mergedLow + portN18Segment200 + portN18Write9, false},
		{"never_declared_tier_in_merged_period", portN18Base + mergedLow + portN18Peak + "cache_write=3.0\n" + portN18ActivePeriod + portN18Write9, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := portLoadN18(t, tc.source)
			q := p.Estimate("m", unknown, at)
			coreWant(t, q, "18", "m", MatchFull, !tc.estimated)
			if q.CacheWriteSplitEstimated != tc.estimated || q.Unknown.CacheWrite != 0 {
				t.Fatalf("unknown event split evidence=%+v, estimated=%t", q, tc.estimated)
			}
			q = p.Estimate("m", known, at)
			coreWant(t, q, "0", "m", MatchFull, false)
			if q.CacheWriteSplitEstimated || q.Unknown.CacheWrite != 2_000_000 {
				t.Fatalf("known event split with no eligible rate must be unpriced: %+v", q)
			}
		})
	}
}

// n18_cache_tier_pricing.rs:1847. The no-evidence branch is only a valid
// witness if the very same period is seen working when it actually matches.
func TestPortN18NonMatchingLayersCannotTaintCurrentQuote(t *testing.T) {
	const inactiveSegment = "[[model.segment]]\nlabel='<200K-irrelevant'\nmin_tokens=0\nmax_tokens=100\ninput=6.0\ncache_write_5m=7.5\ncache_write_1h=12.0\n"
	const lateSchedule = "[[model.schedule]]\nlabel='never'\ntimezone='UTC'\ncache_write=9.0\n[[model.schedule.period]]\nstart_time='23:00'\nend_time='23:59'\ncache_write=9.0\ncache_write_5m=7.5\ncache_write_1h=12.0\n"
	p := portLoadN18(t, portN18Base+"cache_write=2.0\n"+inactiveSegment+lateSchedule+portN18Peak+portN18Write9+portN18ActivePeriod+portN18Write9)
	at8 := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
	late := time.Date(2026, 7, 17, 23, 30, 0, 0, time.UTC)
	split := portSplitN18(1_000_000, 1_000_000)
	q := p.Estimate("m", model.TokenCounts{CacheWrite: 2_000_000}, at8)
	coreWant(t, q, "18", "m", MatchFull, true)
	if q.CacheWriteSplitEstimated || q.Matched.ScheduleLabel == nil ||
		q.ExcludedIncompleteSchedules != 0 || q.ExcludedCandidateWarning != nil {
		t.Fatalf("inactive split evidence affected morning quote: %+v", q)
	}
	q = p.Estimate("m", split, at8)
	coreWant(t, q, "0", "m", MatchFull, false)
	if q.Unknown.CacheWrite != 2_000_000 || q.CacheWriteSplitEstimated {
		t.Fatalf("morning split incorrectly priced: %+v", q)
	}
	q = p.Estimate("m", split, late)
	coreWant(t, q, "19.5", "m", MatchFull, true)
	if q.Matched.ScheduleLabel == nil || *q.Matched.ScheduleLabel != "never" || q.Unknown.CacheWrite != 0 {
		t.Fatalf("expected active late-period split evidence: %+v", q)
	}
}

// n18_cache_tier_pricing.rs:160,640,676,707,736. Derivation belongs to
// the exact vendor and current base/segment rate pair, not a channel name
// that appears elsewhere or an older segment's multiplier.
func TestPortN18ModelsDevDerivationNeedsCurrentOfficialProof(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "pricing-modelsdev.json")
	const snapshotHead = `{"v":4,"synced_at":"t","entries":[`
	const baseRows = `{"id":"anthropic/claude-sonnet-4-5","name":"Claude Sonnet 4.5","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75},{"id":"bedrock/sonnet-x","name":"Bedrock Sonnet X","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75},{"id":"acme/sol","name":"Sol","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75},{"id":"anthropic/offratio","name":"Odd","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":4.0}`
	load := func(encoded string) *Pricing {
		t.Helper()
		portWritePriceFile(t, path, snapshotHead+encoded+"]}")
		out := Load(SourcePaths{ModelsDev: path})
		if len(out.Warnings()) != 0 {
			t.Fatalf("valid source tiers failed: %v", out.Warnings())
		}
		return out.Pricing
	}
	p := load(baseRows)
	at := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
	million := portSplitN18(1_000_000, 1_000_000)
	official := "anthropic/claude-sonnet-4-5"
	coreWant(t, p.Estimate(official, million, at), "9.75", official, MatchFull, true)
	unknown := p.Estimate(official, model.TokenCounts{CacheWrite: 2_000_000}, at)
	coreWant(t, unknown, "7.5", official, MatchFull, false)
	if !unknown.CacheWriteSplitEstimated || unknown.Unknown.CacheWrite != 0 {
		t.Fatalf("invalid derived split quote: %+v", unknown)
	}
	for _, raw := range []string{"bedrock/sonnet-x", "acme/sol", "anthropic/offratio"} {
		q := p.Estimate(raw, portSplitN18(400_000, 600_000), at)
		coreWant(t, q, "0", raw, MatchFull, false)
		if q.Unknown.CacheWrite != 1_000_000 || q.CacheWriteSplitEstimated {
			t.Fatalf("borrowed official tier: %+v", q)
		}
	}
	for _, tc := range []struct {
		name, id, body, want string
		ok                   bool
	}{
		{"current_high_segment_proves_tiers", "anthropic/claude-x", `{"id":"anthropic/claude-x","name":"X","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75,"segments":[{"label":">272K","min_tokens":272001,"input":6.0,"output":30.0,"cache_read":0.6,"cache_write":7.5}]}`, "19.5", true},
		{"only_base_tiers_not_allowed_in_segment", "anthropic/claude-x", `{"id":"anthropic/claude-x","name":"X","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75,"segments":[{"label":">272K","min_tokens":272001,"input":6.0,"output":30.0,"cache_read":0.6,"cache_write":9.0}]}`, "0", false},
		{"no_evidence_in_either_layer", "anthropic/claude-x", `{"id":"anthropic/claude-x","name":"X","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":4.0,"segments":[{"label":">272K","min_tokens":272001,"input":6.0,"output":30.0,"cache_read":0.6,"cache_write":9.0}]}`, "0", false},
		{"nonofficial_even_if_numbers_match", "bedrock/claude-x", `{"id":"bedrock/claude-x","name":"X","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75,"segments":[{"label":">272K","min_tokens":272001,"input":6.0,"output":30.0,"cache_read":0.6,"cache_write":7.5}]}`, "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := load(tc.body).Estimate(tc.id, million, at)
			coreWant(t, q, tc.want, tc.id, MatchFull, tc.ok)
			if q.SegmentLabel == nil || *q.SegmentLabel != ">272K" || q.CacheWriteSplitEstimated ||
				(q.Unknown.CacheWrite == 0) != tc.ok ||
				(!tc.ok && q.Unknown.CacheWrite != 2_000_000) {
				t.Fatalf("current segment witness not independently validated: %+v", q)
			}
		})
	}
}

// n18_cache_tier_pricing.rs:766,936. Invalid cache tiers must be surfaced
// regardless of where they appear; neither other valid prices nor a live
// tier selector can hide invalid input.
func TestPortN18InvalidTierRatesRetainSourceAndModelDiagnostics(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	external, md := filepath.Join(root, "pricing.toml"), filepath.Join(root, "pricing-modelsdev.json")
	at := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
	split := portSplitN18(1_000_000, 1_000_000)
	for _, tc := range []struct {
		name, body string
	}{
		{"negative", "cache_write_5m=-1.0\ncache_write_1h=6.0\n"},
		{"nonfinite", "cache_write_5m=nan\ncache_write_1h=6.0\n"},
		{"dependent_not_valid_in_write_tier", "cache_write_5m='same_as_input'\ncache_write_1h=6.0\n"},
		{"segment_negative", n18TierSuffix + portN18Segment200 + "cache_write_5m=-1.0\n"},
		{"schedule_negative", n18TierSuffix + portN18Peak + "cache_write_5m=-1.0\n"},
		{"period_negative", n18TierSuffix + portN18Peak + portN18ActivePeriod + "cache_write_5m=-1.0\n"},
		{"schedule_segment_negative", n18TierSuffix + portN18Peak + "[[model.schedule.segment]]\nmin_tokens=200000\ncache_write_1h=-1.0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			portWritePriceFile(t, external, portN18Base+"cache_write=3.75\n"+tc.body)
			o := Load(SourcePaths{External: external})
			w := strings.Join(o.Warnings(), "\n")
			if o.Pricing.Estimate("m", split, at) != nil ||
				(!strings.Contains(w, "分档") && !strings.Contains(w, "cache_write_5m") && !strings.Contains(w, "cache_write_1h")) {
				t.Fatalf("illegal external tier admitted or no diagnostic: %+v", o)
			}
		})
	}
	for _, tc := range []struct {
		name, raw string
		badNumber bool
	}{
		{"md_negative", `{"v":4,"synced_at":"t","entries":[{"id":"anthropic/claude-x","name":"X","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75,"cache_write_5m":-1.0,"cache_write_1h":6.0}]}`, false},
		{"md_out_of_range", `{"v":4,"synced_at":"t","entries":[{"id":"anthropic/claude-x","name":"X","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75,"cache_write_5m":1e1001,"cache_write_1h":6.0}]}`, true},
		{"md_segment_negative", `{"v":4,"synced_at":"t","entries":[{"id":"anthropic/claude-x","name":"X","input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75,"segments":[{"label":">272K","min_tokens":272001,"input":6.0,"output":30.0,"cache_read":0.6,"cache_write":7.5,"cache_write_1h":-1.0}]}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			portWritePriceFile(t, md, tc.raw)
			o := Load(SourcePaths{ModelsDev: md})
			w := strings.Join(o.Warnings(), "\n")
			if o.Pricing.Estimate("anthropic/claude-x", split, at) != nil || w == "" ||
				(tc.badNumber && !strings.Contains(w, "pricing-modelsdev.json")) ||
				(!tc.badNumber && !strings.Contains(w, "claude-x")) {
				t.Fatalf("illegal models.dev tier admitted or not identified: %+v", o)
			}
		})
	}
}

// n18_cache_tier_pricing.rs:80,122,140,227,279,328,516,557,588,873,1796.
// Verify the flat token basis, exact costs and labels, and owned tier/merged
// line diagnostics through actual TOML, not through standalone rate math.
func TestPortN18ExactLineBasisAndMixedRequestEvidence(t *testing.T) {
	const id = "claude-sonnet-4-5"
	const modelHead = "[[model]]\nprefix='claude-sonnet-4-5'\ninput=3.0\noutput=15.0\ncache_read=0.3\ncache_write=3.75\n"
	const notier = "[[model]]\nprefix='acme/one-price-model'\ninput=2.0\noutput=10.0\ncache_write=2.5\n"
	at := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
	split := portSplitN18(1_000_000, 1_000_000)
	p := portLoadN18(t, modelHead+n18TierSuffix+notier)
	both := p.Estimate(id, split, at)
	coreWant(t, both, "9.75", id, MatchFull, true)
	if both.BasisValue != 2_000_000 || split.Total().String() != "2000000" || both.CacheWriteSplitEstimated ||
		split.CacheWrite5m+split.CacheWrite1h != split.CacheWrite {
		t.Fatalf("sub-buckets duplicated flat basis: %+v", both)
	}
	for _, q := range []struct {
		kind CostLineKind
		rate string
	}{{CostCacheWrite5m, "3.75"}, {CostCacheWrite1h, "6"}} {
		found := false
		for _, ln := range both.Lines {
			if ln.Kind == CostCacheWrite {
				t.Fatal("split quote also emitted merged write")
			}
			if ln.Kind != q.kind {
				continue
			}
			found = true
			if ln.Tokens != 1_000_000 || ln.UnitPrice == nil || ln.UnitPrice.String() != q.rate ||
				ln.Subtotal.String() != q.rate || !ln.Priced {
				t.Fatalf("wrong priced split: %+v", ln)
			}
		}
		if !found {
			t.Fatalf("missing line %s", q.kind)
		}
	}
	a, b := p.Estimate(id, portSplitN18(1_000_000, 0), at), p.Estimate(id, portSplitN18(0, 1_000_000), at)
	if a == nil || b == nil || !a.Complete || !b.Complete {
		t.Fatalf("single split quotes: %+v / %+v", a, b)
	}
	sum, err := a.Cost.CheckedAdd(b.Cost)
	if err != nil || sum.Cmp(both.Cost) != 0 {
		t.Fatalf("split prices do not sum: %s vs %s, %v", sum, both.Cost, err)
	}
	conventional := p.Estimate(id, model.TokenCounts{CacheWrite: 2_000_000}, at)
	coreWant(t, conventional, "7.5", id, MatchFull, false)
	if !conventional.CacheWriteSplitEstimated || conventional.Unknown.CacheWrite != 0 {
		t.Fatalf("missing event split isn't a tier estimate: %+v", conventional)
	}
	c := p.Estimate(id, model.TokenCounts{CacheWrite: 1_000_000}, at)
	if c == nil || c.Complete || !c.CacheWriteSplitEstimated {
		t.Fatalf("mixed row quote: %+v", c)
	}
	sum, err = sum.CheckedAdd(c.Cost)
	if err != nil || sum.String() != "13.5" {
		t.Fatalf("quoted combined sum %s: %v", sum, err)
	}
	no := p.Estimate("acme/one-price-model", portSplitN18(400000, 600000), at)
	coreWant(t, no, "0", "acme/one-price-model", MatchFull, false)
	if no.CacheWriteSplitEstimated || no.Unknown.CacheWrite != 1_000_000 {
		t.Fatalf("missing tier rate disguised as estimate: %+v", no)
	}

	e := model.UsageEvent{TS: at, Agent: model.ClaudeCode, Model: "m", SessionID: "s", Project: "p", RecordID: "r", InputTokens: 1,
		OutputTokens: 2, CacheWriteTokens: 9, CacheReadTokens: 3, CacheWrite5m: 4, CacheWrite1h: 5, CacheWriteSplitKnown: true}
	if err := e.ValidateBuckets(); err != nil || e.TokenCounts().Total().String() != "15" {
		t.Fatalf("split sub-buckets polluted UsageEvent: %+v / %v", e, err)
	}

	// A segment may affect the prompt tier while cache sub-buckets keep
	// their exact flat prices, and absent cache-read rate is not free.
	tiered := portLoadN18(t, "[[model]]\nprefix='tiered'\ninput=3.0\noutput=15.0\ncache_write=3.75\n"+n18TierSuffix+portN18Segment200+"output=30.0\n")
	used := portSplitN18(1_000_000, 0)
	used.CacheRead = 200_000
	q := tiered.Estimate("tiered", used, at)
	coreWant(t, q, "3.75", "tiered", MatchFull, false)
	if q.SegmentLabel == nil || *q.SegmentLabel != ">200K" || q.Unknown.CacheRead != 200_000 || q.BasisValue != 1_200_000 {
		t.Fatalf("tiered write prevented other bucket/segment evidence: %+v", q)
	}
	for _, ln := range q.Lines {
		if ln.Kind == CostCacheRead && (ln.UnitPrice != nil || ln.Priced) {
			t.Fatalf("invented free cache read: %+v", ln)
		}
	}
	q = portLoadN18(t, portN18Base+"cache_write=3.75\n"+n18TierSuffix+portN18Peak+"input=6\ncache_write_5m=9\ncache_write_1h=15\n"+portN18ActivePeriod).Estimate("m", split, at)
	coreWant(t, q, "24", "m", MatchFull, true)
	if q.Matched.ScheduleLabel == nil || *q.Matched.ScheduleLabel != "peak" {
		t.Fatalf("schedule tiers do not override base: %+v", q)
	}
	p = portLoadN18(t, portN18Base+"cache_write=3.75\n")
	q = p.Estimate("m", split, at)
	coreWant(t, q, "0", "m", MatchFull, false)
	if q.Unknown.CacheWrite != 2_000_000 {
		t.Fatalf("missing current split tier price: %+v", q)
	}
	q = p.Estimate("m", model.TokenCounts{CacheWrite: 2_000_000}, at)
	coreWant(t, q, "7.5", "m", MatchFull, true)
	if q.CacheWriteSplitEstimated {
		t.Fatalf("compatible untiered quote presented as estimate: %+v", q)
	}
	const candidate = "[[model]]\nprefix='chan-m/x'\ninput=3.0\noutput=15.0\ncache_write=2.0\n"
	const lower = "[[model]]\nprefix='chan-c/x'\ninput=3.0\noutput=15.0\ncache_write=1.0\n"
	p = portLoadN18(t, candidate+portN18Segment200+portN18Write9+portN18Peak+portN18Write9+portN18ActivePeriod+portN18Write9+lower)
	q = p.Estimate("chan-m/x", model.TokenCounts{CacheWrite: 2_000_000}, at)
	coreWant(t, q, "18", "chan-m/x", MatchFull, true)
	if q.Matched.CandidateCount != 2 || q.Matched.Reason != "highest_complete_cost" ||
		q.CacheWriteSplitEstimated || q.ExcludedCandidateWarning != nil {
		t.Fatalf("period/segment no-tier compatibility lost in two-candidate selection: %+v", q)
	}
}
