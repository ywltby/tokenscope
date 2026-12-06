package integration_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
)

const portWorldDay = "2026-11-16"
const portMillion = 1_000_000

func portWorldModel(id, prices string) string {
	return "[[model]]\nprefix='" + id + "'\n" + prices
}

func portWorldSchedule(zone, prices string) string {
	return "[[model.schedule]]\ntimezone='" + zone + "'\n" + prices
}

func portWorldPeriod(start, end, weekdays, prices string) string {
	return "[[model.schedule.period]]\nstart_time='" + start + "'\nend_time='" + end + "'\n" + weekdays + prices
}

func portWorldPair(input, output uint64) model.TokenCounts {
	return model.TokenCounts{Input: input, Output: output}
}

func portWorldCheck(t *testing.T, p *pricing.Pricing, modelID, date, zone string, used model.TokenCounts, n uint64, cost string, unknown model.TokenCounts, split bool) {
	t.Helper()
	g := portRollupGroup(t, p, modelID, date, zone, used, n)
	got := ""
	if g.TotalCostUSD != nil {
		got = g.TotalCostUSD.String()
	}
	if got != cost || g.UnknownTokens.Input.String() != strconv.FormatUint(unknown.Input, 10) ||
		g.UnknownTokens.Output.String() != strconv.FormatUint(unknown.Output, 10) ||
		g.UnknownTokens.CacheRead.String() != strconv.FormatUint(unknown.CacheRead, 10) ||
		g.UnknownTokens.CacheWrite.String() != strconv.FormatUint(unknown.CacheWrite, 10) ||
		g.UnknownPricing == unknown.Total().IsZero() || g.CacheWriteSplitEstimated != split {
		t.Fatalf("daily %s/%s cost=%q unknown=%+v split=%t, want cost=%q unknown=%+v split=%t", modelID, date, got, g.UnknownTokens, g.CacheWriteSplitEstimated, cost, unknown, split)
	}
}

func portWorldRequestParts(t *testing.T, p *pricing.Pricing, raw string, used []model.TokenCounts, amount, inputCost string) {
	t.Helper()
	var sum, input decimal.Decimal
	var aggregate model.BigTokenCounts
	for i, tokens := range used {
		est := p.Estimate(raw, tokens, time.Date(2026, 11, 16, 9+i, 0, 0, 0, time.UTC))
		if est == nil || !est.Complete {
			t.Fatalf("eligible request %d not completely priced: %+v", i, est)
		}
		aggregate = aggregate.AddCounts(tokens)
		var err error
		sum, err = sum.CheckedAdd(est.Cost)
		if err != nil {
			t.Fatal(err)
		}
		for _, ln := range est.Lines {
			if ln.Kind == pricing.CostInput {
				input, err = input.CheckedAdd(ln.Subtotal)
				if err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if aggregate.Input.String() != "1000000" || aggregate.Output.String() != "1000000" || sum.String() != amount ||
		(inputCost != "" && input.String() != inputCost) {
		t.Fatalf("request counterexample isn't a 1M/1M decomposition: input=%s output=%s cost=%s input cost=%s", aggregate.Input, aggregate.Output, sum, input)
	}
}

func TestPortRollupR6TimeWorldsAndDailyDecomposition(t *testing.T) {
	// round6:115,183,270,337,369,400,452,480.
	const one = "input=1.0\n"
	const a = "input=3.0\noutput=1.0\n"
	const b = "input=1.0\noutput=3.0\n"
	const bothBase = "input=1.0\noutput=1.0\n"
	const weekday = "weekdays=['mon']\n"
	zone := portWorldModel("timezone-impossible", bothBase) + portWorldSchedule("Asia/Shanghai", "") + portWorldPeriod("00:00", "01:00", weekday, "input=0.1\n")
	input := portWorldPair(portMillion, 0)
	for _, tc := range []struct {
		id, date, tz, toml, want string
		stamps                   []struct{ local, want string }
	}{
		{"partial-overlap", portWorldDay, "UTC", portWorldModel("partial-overlap", one) + portWorldSchedule("UTC", "input=3.0\n") + portWorldPeriod("08:00", "12:00", "", "input=2.0\n") + portWorldSchedule("UTC", one) + portWorldPeriod("10:00", "14:00", "", "input=3.0\n"), "",
			[]struct{ local, want string }{{"09:00", "2"}, {"11:00", "3"}, {"15:00", "3"}}},
		{"timezone-impossible", portWorldDay, "UTC", zone, "1", []struct{ local, want string }{{"00:00", "1"}, {"12:00", "1"}, {"23:59", "1"}}},
		{"fo", portWorldDay, "UTC", portWorldModel("fo", "input=3.0\n") + portWorldSchedule("UTC", "input=3.0\n") + portWorldPeriod("08:00", "12:00", "", "input=3.0\n") + portWorldPeriod("08:00", "12:00", "", "input=3.0\n"), "3", nil},
		{"no", portWorldDay, "UTC", portWorldModel("no", "input=5.0\n") + portWorldSchedule("UTC", "input=5.0\n") + portWorldPeriod("08:00", "12:00", "", "input=2.0\n") + portWorldPeriod("12:00", "16:00", "", "input=4.0\n"), "", nil},
		{"timezone-impossible", "2026-11-15", "UTC", zone, "", []struct{ local, want string }{{"16:30", "0.1"}}},
		{"dom", portWorldDay, "UTC", portWorldModel("dom", one) + portWorldSchedule("UTC", "input=3.0\n") + portWorldSchedule("UTC", "input=2.0\n"), "3", nil},
		{"dst", "2026-03-08", "America/New_York", portWorldModel("dst", one) + portWorldSchedule("America/New_York", "input=99.0\n"), "99", nil},
	} {
		t.Run(tc.id+tc.date, func(t *testing.T) {
			p := portRollupPrices(t, tc.toml, "")
			for _, w := range tc.stamps {
				portQuote(t, p, tc.id, tc.date+"T"+w.local+":00Z", input, w.want, true, false)
			}
			var unknown model.TokenCounts
			if tc.want == "" {
				unknown = input
			}
			portWorldCheck(t, p, tc.id, tc.date, tc.tz, input, 1, tc.want, unknown, false)
		})
	}
	id := "composition-competition"
	p := portRollupPrices(t, portWorldModel(id, bothBase)+portWorldSchedule("UTC", a)+portWorldSchedule("UTC", b), "")
	balanced := portWorldPair(500000, 500000)
	portWorldRequestParts(t, p, id, []model.TokenCounts{balanced, balanced}, "4", "")
	portWorldRequestParts(t, p, id, []model.TokenCounts{portWorldPair(portMillion, 0), portWorldPair(0, portMillion)}, "6", "")
	tokens := portWorldPair(portMillion, portMillion)
	portWorldCheck(t, p, id, portWorldDay, "UTC", tokens, 2, "", tokens, false)
}

func TestPortRollupR9SameTotalsDifferentPerComponentCost(t *testing.T) {
	// round9:106,188,199,212,243,299,348,397.
	const a = "input=3.0\noutput=1.0\n"
	const b = "input=2.0\noutput=1.5\n"
	sched := func(f string) string { return portWorldSchedule("UTC", f) }
	same := portWorldModel("unequal-ratio", "")
	p := portRollupPrices(t, same+sched(a)+sched(b), "")
	balanced := portWorldPair(500000, 500000)
	pair := portWorldPair(portMillion, portMillion)
	portWorldRequestParts(t, p, "unequal-ratio", []model.TokenCounts{balanced, balanced}, "4", "3")
	portWorldRequestParts(t, p, "unequal-ratio", []model.TokenCounts{portWorldPair(900000, 0), portWorldPair(100000, portMillion)}, "4.4", "2.9")
	portWorldCheck(t, p, "unequal-ratio", portWorldDay, "UTC", pair, 2, "", pair, false)
	p = portRollupPrices(t, same+sched(b)+sched(a), "")
	portWorldCheck(t, p, "unequal-ratio", portWorldDay, "UTC", pair, 2, "", pair, false)
	for _, tc := range []struct {
		id, body, amount string
		n                uint64
		used, unknown    model.TokenCounts
	}{
		{"dominant", portWorldModel("dominant", "") + sched(a) + sched("input=2.0\noutput=0.5\n"), "4", 2, pair, model.TokenCounts{}},
		{"common", portWorldModel("common", "input=1\ncache_read=1\n") + sched(a) + sched("input=1.0\noutput=3.0\n"), "1", 2, model.TokenCounts{Input: portMillion, Output: portMillion, CacheRead: portMillion}, pair},
		{"partial", portWorldModel("partial", "") + sched("input=1.0\n"), "1", 1, pair, portWorldPair(0, portMillion)},
		{"two-partials", portWorldModel("two-partials", "") + sched("input=1.0\n") + sched("output=2.0\n"), "", 2, pair, pair},
		{"base-cache-only", portWorldModel("base-cache-only", "cache_read=1\n") + sched("input=1.0\n"), "1", 2, pair, portWorldPair(0, portMillion)},
	} {
		t.Run(tc.id, func(t *testing.T) {
			p := portRollupPrices(t, tc.body, "")
			if tc.id == "two-partials" {
				r := p.Estimate(tc.id, pair, portRollupStamp(t, portWorldDay+"T12:00:00Z"))
				if r == nil || r.Complete || r.Cost.String() != "2" || r.Unknown != portWorldPair(portMillion, 0) {
					t.Fatalf("combined request not a competing partial: %+v", r)
				}
			}
			portWorldCheck(t, p, tc.id, portWorldDay, "UTC", tc.used, tc.n, tc.amount, tc.unknown, false)
		})
	}
}

func TestPortRollupR10CrossCandidateDecompositionAndSplitBeingEstimated(t *testing.T) {
	// round10:109,133,150,173,201,238,257,281,324.
	const a = "input=3.0\noutput=1.0\n"
	const b = "input=1.0\noutput=3.0\n"
	const common = "cache_read=1.0\n"
	modelQuote := portWorldModel
	crossA, crossB := modelQuote("provider-a/cross-model", a), modelQuote("provider-b/cross-model", b)
	balanced := portWorldPair(500000, 500000)
	pair := portWorldPair(portMillion, portMillion)
	p := portRollupPrices(t, crossA+crossB, "")
	portWorldRequestParts(t, p, "cross-model", []model.TokenCounts{balanced, balanced}, "4", "")
	portWorldRequestParts(t, p, "cross-model", []model.TokenCounts{portWorldPair(portMillion, 0), portWorldPair(0, portMillion)}, "6", "")
	portWorldCheck(t, p, "cross-model", portWorldDay, "UTC", pair, 2, "", pair, false)
	p = portRollupPrices(t, crossB+crossA, "")
	portWorldCheck(t, p, "cross-model", portWorldDay, "UTC", pair, 2, "", pair, false)
	for _, tc := range []struct {
		id, body, amount string
		used, unknown    model.TokenCounts
	}{
		{"dominant-model", modelQuote("provider-a/dominant-model", a) + modelQuote("provider-b/dominant-model", "input=2.0\noutput=0.5\n"), "4", pair, model.TokenCounts{}},
		{"common-model", modelQuote("provider-a/common-model", a+common) + modelQuote("provider-b/common-model", b+common), "1", model.TokenCounts{Input: portMillion, Output: portMillion, CacheRead: portMillion}, pair},
		{"solo-model", modelQuote("solo-model", a), "4", pair, model.TokenCounts{}},
		{"partial-model", modelQuote("provider-a/partial-model", "input=1.0\n") + modelQuote("provider-b/partial-model", "output=2.0\n"), "", pair, pair},
	} {
		t.Run(tc.id, func(t *testing.T) {
			portWorldCheck(t, portRollupPrices(t, tc.body, ""), tc.id, portWorldDay, "UTC", tc.used, 2, tc.amount, tc.unknown, false)
		})
	}
	const split = "cache_write=3.0\ncache_write_5m=3.0\ncache_write_1h=6.0\n"
	const only = "tier-single"
	const competing = "tier-competition"
	writes := model.TokenCounts{CacheWrite: portMillion}
	p = portRollupPrices(t, modelQuote(competing, "")+portWorldSchedule("UTC", split)+portWorldSchedule("UTC", "cache_write=1.0\n"), "")
	portQuote(t, p, competing, portWorldDay+"T12:00:00Z", writes, "1", true, false)
	portWorldCheck(t, p, competing, portWorldDay, "UTC", writes, 1, "1", model.TokenCounts{}, false)
	p = portRollupPrices(t, modelQuote(only, split), "")
	at := portRollupStamp(t, portWorldDay+"T12:00:00Z")
	day := portRollupStamp(t, portWorldDay+"T00:00:00Z")
	for _, q := range []*pricing.CostEstimate{p.Estimate(only, writes, at), p.EstimateRollup(only, writes, &day, time.UTC)} {
		if q == nil || q.Complete || !q.CacheWriteSplitEstimated || q.Cost.String() != "3" || !q.Unknown.Total().IsZero() {
			t.Fatalf("merged-only split estimate state lost: %+v", q)
		}
		seen := false
		for _, ln := range q.Lines {
			seen = seen || ln.Kind == pricing.CostCacheWrite && ln.Priced && ln.Tokens == portMillion
		}
		if !seen {
			t.Fatal("merged split estimate failed to disclose priced usage")
		}
	}
	portWorldCheck(t, p, only, portWorldDay, "UTC", writes, 1, "3", model.TokenCounts{}, true)
}
