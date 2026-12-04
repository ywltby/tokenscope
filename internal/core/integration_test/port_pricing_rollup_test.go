package integration_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func portRollupPrices(t *testing.T, external, router string) *pricing.Pricing {
	t.Helper()
	root := testutil.RecycledTempDir(t)
	paths := pricing.SourcePaths{External: filepath.Join(root, "pricing.toml")}
	portWrite(t, paths.External, external)
	if router != "" {
		paths.OpenRouter = filepath.Join(root, "pricing-openrouter.json")
		portWrite(t, paths.OpenRouter, router)
	}
	result := pricing.Load(paths)
	if len(result.Warnings()) != 0 {
		t.Fatalf("fixture prices: %v", result.Warnings())
	}
	return result.Pricing
}

func portRollupStamp(t *testing.T, stamp string) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		t.Fatal(err)
	}
	return tm
}

func portRollupGroup(t *testing.T, p *pricing.Pricing, raw, date, zone string, tokens model.TokenCounts, requests uint64) aggregate.Group {
	t.Helper()
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	daily := []aggregate.RollupContribution{{Day: date, SourceTZ: zone, Model: raw, Source: "synthetic-only", App: model.ClaudeCode, Tokens: tokens, Requests: requests}}
	result, err := aggregate.AggregateWithRollups(nil, daily, aggregate.ByModel, loc, p)
	if err != nil {
		t.Fatal(err)
	}
	if result.Totals.Requests != requests {
		t.Fatalf("daily requests=%d want %d", result.Totals.Requests, requests)
	}
	return result.Totals
}

func portQuote(t *testing.T, p *pricing.Pricing, raw, stamp string, tokens model.TokenCounts, cost string, complete, estimated bool) {
	t.Helper()
	q := p.Estimate(raw, tokens, portRollupStamp(t, stamp))
	if q == nil || q.Cost.String() != cost || q.Complete != complete || q.CachePriceZeroEstimated != estimated || !q.Unknown.Total().IsZero() {
		t.Fatalf("%s at %s, usage %+v: quote=%+v want cost=%s complete=%t zeroEstimated=%t", raw, stamp, tokens, q, cost, complete, estimated)
	}
}

// rollup_applicability_round8.rs::spring_forward_transition_splits_real_price_window.
func TestPortRollupR8SpringForwardCutsWindow(t *testing.T) {
	const gapPrice = "[[model]]\nprefix='spring-gap'\ninput=1.0\n[[model.schedule]]\ntimezone='America/New_York'\n[[model.schedule.period]]\nweekdays=['sun']\n"
	p := portRollupPrices(t, gapPrice+"start_time='01:45'\nend_time='02:30'\ninput=10.0\n", "")
	tokens := model.TokenCounts{Input: 1_000_000}
	for _, tc := range []struct{ utc, cost string }{
		{"06:30", "1"}, {"06:50", "10"}, {"07:10", "1"}, {"06:44", "1"}, {"06:45", "10"},
	} {
		portQuote(t, p, "spring-gap", "2026-03-08T"+tc.utc+":00Z", tokens, tc.cost, true, false)
	}
	g := portRollupGroup(t, p, "spring-gap", "2026-03-08", "America/New_York", tokens, 1)
	if !g.UnknownPricing || g.UnknownTokens.Input.String() != "1000000" || g.TotalCostUSD != nil {
		t.Fatalf("price not provable on spring-forward: %+v", g)
	}
	p = portRollupPrices(t, gapPrice+"start_time='02:10'\nend_time='02:20'\ninput=10.0\n", "")
	g = portRollupGroup(t, p, "spring-gap", "2026-03-08", "America/New_York", tokens, 1)
	if g.TotalCostUSD == nil || g.TotalCostUSD.String() != "1" || g.UnknownPricing {
		t.Fatalf("impossible local interval should not add a quote: %+v", g)
	}
}

// rollup_applicability_round8.rs::incomplete_rule_cannot_win_requests_that_carry_cache_read.
func TestPortRollupR8IncompleteRuleCannotPriceCacheRead(t *testing.T) {
	p := portRollupPrices(t, "[[model]]\nprefix='read-winner'\ninput=1.0\n[[model.schedule]]\ntimezone='UTC'\noutput=1.0\ncache_read=1.0\n[[model.schedule]]\ntimezone='UTC'\noutput=3.0\n", "")
	tokens := model.TokenCounts{Output: 1_000_000, CacheRead: 1_000_000}
	portQuote(t, p, "read-winner", "2026-03-08T00:00:00Z", tokens, "2", true, false)
	portQuote(t, p, "read-winner", "2026-03-08T01:00:00Z", model.TokenCounts{CacheRead: 1_000_000}, "1", true, false)
	portQuote(t, p, "read-winner", "2026-03-08T02:00:00Z", model.TokenCounts{Output: 1_000_000}, "3", true, false)
	g := portRollupGroup(t, p, "read-winner", "2026-03-08", "UTC", tokens, 2)
	if g.UnknownTokens.CacheRead.String() != "0" || g.UnknownTokens.Output.String() != "1000000" ||
		g.TotalCostUSD == nil || g.TotalCostUSD.String() != "1" || !g.CostPartiallyUnknown || !g.UnknownPricing {
		t.Fatalf("only read cost determined by all request-winning rules: %+v", g)
	}
}

// Covers the four tests in rollup_applicability_round11.rs, preserving the
// distinction between exact zero and proved pricing using an assumed zero.
func TestPortRollupR11ExplicitAndAssumedZeroEvidence(t *testing.T) {
	const external = "[[model]]\nprefix='external/mixed-zero'\ninput=1.0\ncache_read=0.0\ncache_write=1.0\ncache_write_5m=1.0\ncache_write_1h=2.0\n"
	mixed := portRollupPrices(t, external, `{"v":2,"synced_at":"2026-11-16T00:00:00Z","entries":[{"id":"provider/mixed-zero","name":null,"prompt":0.000001,"completion":0.000001,"cache_read":null,"cache_write":0.000002}]}`)
	at := "2026-11-16T12:00:00Z"
	const million = 1_000_000
	read := model.TokenCounts{CacheRead: million}
	both := model.TokenCounts{CacheRead: million, CacheWrite: million}
	portQuote(t, mixed, "mixed-zero", at, read, "0", true, false)
	portQuote(t, mixed, "mixed-zero", at, model.TokenCounts{CacheWrite: million}, "2", true, false)
	portQuote(t, mixed, "mixed-zero", at, model.TokenCounts{CacheRead: million / 2, CacheWrite: million / 2}, "1", false, true)
	cases := []struct {
		raw, cost string
		p         *pricing.Pricing
		tokens    model.TokenCounts
		requests  uint64
		estimated bool
	}{
		{"mixed-zero", "2", mixed, both, 2, true},
		{"explicit-zero", "0", portRollupPrices(t, "[[model]]\nprefix='explicit-zero'\ninput=1.0\ncache_read=0.0\n", ""), read, 1, false},
		{"assumed-zero", "0", portRollupPrices(t, "[[model]]\nprefix='unused-prefix'\ninput=1.0\n", `{"v":2,"synced_at":"2026-11-16T00:00:00Z","entries":[{"id":"provider/assumed-zero","name":null,"prompt":0.000001,"completion":0.000001,"cache_read":null}]}`), read, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			day := portRollupStamp(t, "2026-11-16T00:00:00Z")
			q := tc.p.EstimateRollup(tc.raw, tc.tokens, &day, time.UTC)
			if q == nil || q.Cost.String() != tc.cost || q.Complete == tc.estimated ||
				q.CachePriceZeroEstimated != tc.estimated || !q.Unknown.Total().IsZero() {
				t.Fatalf("rollup quote=%+v want cost=%s estimated=%t", q, tc.cost, tc.estimated)
			}
			g := portRollupGroup(t, tc.p, tc.raw, "2026-11-16", "UTC", tc.tokens, tc.requests)
			if g.TotalCostUSD == nil || g.TotalCostUSD.String() != tc.cost || g.CostUSD.String() != tc.cost ||
				g.CachePriceZeroEstimated != tc.estimated || g.UnknownPricing || !g.UnknownTokens.Total().IsZero() {
				t.Fatalf("rollup aggregate lost money/assumption distinction: %+v", g)
			}
		})
	}
}

// rollup_applicability_round7.rs:111,191. Retain a provable amount even when
// the daily pool cannot tell which schedule applied to a different bucket.
func TestPortRollupR7PartialInputAndCommonCacheRead(t *testing.T) {
	const partial = "[[model]]\nprefix='partial-one-rule'\ninput=1.0\n[[model.schedule]]\ntimezone='UTC'\ninput=1.0\n"
	const common = "[[model]]\nprefix='common-part'\ninput=1.0\noutput=1.0\ncache_read=1.0\n[[model.schedule]]\ntimezone='UTC'\ninput=3.0\noutput=1.0\n[[model.schedule]]\ntimezone='UTC'\ninput=1.0\noutput=3.0\n"
	const m = 1000000
	base := model.TokenCounts{Input: m, Output: m}
	p := portRollupPrices(t, partial, "")
	r := p.Estimate("partial-one-rule", base, portRollupStamp(t, "2026-11-16T12:00:00Z"))
	if r == nil || r.Cost.String() != "1" || r.Unknown.Input != 0 || r.Unknown.Output != m || r.Complete {
		t.Fatalf("partial request lost fixed input amount: %+v", r)
	}
	check := func(g aggregate.Group, input, output string) {
		t.Helper()
		if g.TotalCostUSD == nil || g.TotalCostUSD.String() != "1" || g.UnknownTokens.Input.String() != input ||
			g.UnknownTokens.Output.String() != output || !g.UnknownTokens.CacheRead.IsZero() || !g.CostPartiallyUnknown {
			t.Fatalf("partial daily quote discarded a proven component: %+v", g)
		}
	}
	check(portRollupGroup(t, p, "partial-one-rule", "2026-11-16", "UTC", base, 1), "0", "1000000")
	p = portRollupPrices(t, common, "")
	base.CacheRead = m
	check(portRollupGroup(t, p, "common-part", "2026-11-16", "UTC", base, 2), "1000000", "1000000")
}

// rollup_applicability_round7.rs:249,367. The second fold belongs to the
// source day, and the spring-forward period resumes in real, existent time.
func TestPortRollupR7SecondFoldAndForwardGap(t *testing.T) {
	for _, tc := range []struct {
		name, day, start, end string
		stamps                []struct{ clock, cost string }
	}{
		{"fold-window", "2026-11-01", "01:30", "01:45", []struct{ clock, cost string }{{"06:00", "1"}, {"06:35", "10"}, {"12:00", "1"}, {"06:30", "10"}, {"06:45", "1"}}},
		{"spring-gap", "2026-03-08", "02:30", "03:30", []struct{ clock, cost string }{{"06:00", "1"}, {"07:15", "10"}, {"08:00", "1"}, {"12:00", "1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ext := "[[model]]\nprefix='" + tc.name + "'\ninput=1\n[[model.schedule]]\ntimezone='America/New_York'\n[[model.schedule.period]]\nweekdays=['sun']\nstart_time='" + tc.start + "'\nend_time='" + tc.end + "'\ninput=10\n"
			p := portRollupPrices(t, ext, "")
			tokens := model.TokenCounts{Input: 1_000_000}
			for _, ts := range tc.stamps {
				portQuote(t, p, tc.name, tc.day+"T"+ts.clock+":00Z", tokens, ts.cost, true, false)
			}
			g := portRollupGroup(t, p, tc.name, tc.day, "America/Guatemala", tokens, 1)
			if !g.UnknownPricing || g.UnknownTokens.Input.String() != "1000000" || g.TotalCostUSD != nil {
				t.Fatalf("real same-day rate changes do not prove uniform price: %+v", g)
			}
		})
	}
}
