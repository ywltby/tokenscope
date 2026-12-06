package integration_test

import (
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
)

func rateApplicabilityView(t *testing.T, p *pricing.Pricing, events []model.UsageEvent, daily []aggregate.RollupContribution, by aggregate.GroupBy) aggregate.Aggregated {
	t.Helper()
	res, err := aggregate.AggregateWithRollups(events, daily, by, time.UTC, p)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func rateApplicabilityEvent(raw string, at time.Time, tok model.TokenCounts) model.UsageEvent {
	return model.UsageEvent{TS: at, Agent: model.ClaudeCode, Model: raw, Project: "synthetic-project", SessionID: "synthetic-session",
		InputTokens: tok.Input, OutputTokens: tok.Output, CacheWriteTokens: tok.CacheWrite, CacheReadTokens: tok.CacheRead}
}

func rateApplicabilityDetail(t *testing.T, res aggregate.Aggregated) aggregate.Group {
	t.Helper()
	for _, g := range res.Groups {
		if g.Key != "合计" {
			return g
		}
	}
	t.Fatalf("report has no distinct usage group: %+v", res)
	return aggregate.Group{}
}

func rateApplicabilityAmounts(t *testing.T, g aggregate.Group, cost, total string, unknown model.TokenCounts, estimated, partial bool) {
	t.Helper()
	u := unknown.ToBig()
	if g.CostUSD.String() != cost || portFeeValue(g.TotalCostUSD) != total || g.HasEstimatedCost != estimated || g.CostPartiallyUnknown != partial ||
		g.UnknownTokens.Input.Cmp(u.Input) != 0 || g.UnknownTokens.Output.Cmp(u.Output) != 0 ||
		g.UnknownTokens.CacheWrite.Cmp(u.CacheWrite) != 0 || g.UnknownTokens.CacheRead.Cmp(u.CacheRead) != 0 ||
		g.UnknownPricing == unknown.Total().IsZero() {
		t.Fatalf("model group exact amounts/coverage = %+v, want cost %s total %q unknown %+v estimated=%t partial=%t", g, cost, total, unknown, estimated, partial)
	}
}

// rollup_rate_applicability.rs:103/158/201/238/268/306/351/397/424/446.
func TestPortRollupRateApplicabilityContextCalendarAndFlat(t *testing.T) {
	const (
		base     = "input = 1.0\noutput = 2.0\n"
		segment  = "[[model.segment]]\nmin_tokens = 200000\ninput = 10.0\n"
		schedule = "[[model.schedule]]\ntimezone = 'UTC'\n"
		period   = "[[model.schedule.period]]\n"
		million  = 1_000_000
		sat      = "2026-11-14"
		sun      = "2026-11-15"
		mon      = "2026-11-16"
	)
	for _, tc := range []struct {
		name, raw, rules, date, cost, total, detailCost string
		daily, unknown, detail                          model.TokenCounts
		requests, detailN                               int
		est, partial                                    bool
	}{
		{"context_segments_do_not_assume_base_rate", "tier-model", base + segment, sat, "0", "", "5", portTokens(500_000, 0, 0, 0), portTokens(500_000, 0, 0, 0), portTokens(250_000, 0, 0, 0), 2, 2, false, true},
		{"unconditional_schedule_override_applies", "always-model", base + schedule + "label='always-active'\ninput = 99.0\n", sat, "99", "99", "99", portTokens(million, 0, 0, 0), model.TokenCounts{}, portTokens(million, 0, 0, 0), 1, 1, true, false},
		{"time_limited_schedule_leaves_only_input_unknown", "time-model", "input=2.0\noutput=5.0\n" + schedule + "label='night'\n" + period + "start_time='00:00'\nend_time='01:00'\ninput=0.1\n", sat, "5", "5", "", portTokens(million, million, 0, 0), portTokens(million, 0, 0, 0), model.TokenCounts{}, 1, 0, true, true},
		{"sub_threshold_proves_base_rate", "tier-model", base + segment, sat, "0.1", "0.1", "", portTokens(100_000, 0, 0, 0), model.TokenCounts{}, model.TokenCounts{}, 1, 0, true, false},
		{"weekday_rule_impossible_on_day", "weekday-model", base + schedule + period + "start_time='00:00'\nend_time='12:00'\nweekdays=['sun']\ninput=0.1\n", mon, "1", "1", "1", portTokens(million, 0, 0, 0), model.TokenCounts{}, portTokens(million, 0, 0, 0), 1, 1, true, false},
		{"simultaneous_unconditional_rules_select_highest", "full-day-model", base + schedule + "input=3.0\n" + schedule + "input=2.0\n", sat, "3", "3", "3", portTokens(million, 0, 0, 0), model.TokenCounts{}, portTokens(million, 0, 0, 0), 1, 1, true, false},
		{"same_as_input_resolves_inside_each_world", "read-invariant-model", base + "cache_read='same_as_input'\n" + schedule + period + "start_time='08:00'\nend_time='20:00'\ninput=2.0\ncache_read=1.0\n", sat, "1", "1", "1", portTokens(0, 0, 0, million), model.TokenCounts{}, portTokens(0, 0, 0, million), 1, 1, true, false},
		{"weekday_rule_at_next_day_boundary_excluded", "next-day-model", base + schedule + period + "start_time='00:00'\nend_time='01:00'\nweekdays=['mon']\ninput=0.1\n", sun, "1", "1", "", portTokens(million, 0, 0, 0), model.TokenCounts{}, model.TokenCounts{}, 1, 0, true, false},
		{"weekday_rule_possible_today_needs_time", "monday-model", base + schedule + period + "start_time='00:00'\nend_time='01:00'\nweekdays=['mon']\ninput=0.1\n", mon, "0", "", "", portTokens(million, 0, 0, 0), portTokens(million, 0, 0, 0), model.TokenCounts{}, 1, 0, false, true},
		{"flat_daily_rate_still_applies", "flat-model", base, sat, "2", "2", "", portTokens(million, 500_000, 0, 0), model.TokenCounts{}, model.TokenCounts{}, 1, 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := portRollupPrices(t, "[[model]]\nprefix='"+tc.raw+"'\n"+tc.rules, "")
			at := portRollupStamp(t, tc.date+"T12:00:00Z")
			if tc.detailN > 0 {
				events := make([]model.UsageEvent, tc.detailN)
				for i := range events {
					events[i] = rateApplicabilityEvent(tc.raw, at.Add(time.Duration(i)*time.Minute), tc.detail)
				}
				view := rateApplicabilityView(t, p, events, nil, aggregate.ByModel)
				if view.Totals.CostUSD.String() != tc.detailCost || view.Totals.Requests != uint64(tc.detailN) {
					t.Fatalf("detail-path witness cost: %+v", view.Totals)
				}
			}
			r := portFeeRollup(t, tc.raw, tc.date, tc.daily, "")
			r.Requests = uint64(tc.requests)
			view := rateApplicabilityView(t, p, nil, []aggregate.RollupContribution{r}, aggregate.ByModel)
			rateApplicabilityAmounts(t, rateApplicabilityDetail(t, view), tc.cost, tc.total, tc.unknown, tc.est, tc.partial)
			rateApplicabilityAmounts(t, view.Totals, tc.cost, tc.total, tc.unknown, tc.est, tc.partial)
		})
	}
}

// rollup_rate_applicability.rs:472/500/521/547/576/599/636.
func TestPortRollupRateApplicabilityBasisUnknownAndSourceZero(t *testing.T) {
	const m = 1_000_000
	const day = "2026-11-14"
	stamp := portRollupStamp(t, day+"T12:00:00Z")
	for _, tc := range []struct {
		name, raw, rules, cost, total string
		used, unknown                 model.TokenCounts
		est, partial                  bool
	}{
		{"all_used_tokens_unpriced", "output-only", "output=2.0\n", "0", "", portTokens(m, 0, 0, 0), portTokens(m, 0, 0, 0), false, true},
		{"no_used_tokens_no_subtotal", "output-only", "output=2.0\n", "0", "", model.TokenCounts{}, model.TokenCounts{}, false, false},
		{"explicit_zero_covers_used_tokens", "free-model", "input=0.0\noutput=0.0\ncache_write=0.0\ncache_read=0.0\n", "0", "0", portTokens(m, 0, 0, 0), model.TokenCounts{}, true, false},
		{"output_cost_plus_unknown_cache_write", "zero-input", "input=0.0\noutput=2.0\n", "2", "2", portTokens(0, m, m, 0), portTokens(0, 0, m, 0), true, true},
		{"zero_input_cost_plus_unknown_cache_write", "zero-input", "input=0.0\n", "0", "0", portTokens(m, 0, m, 0), portTokens(0, 0, m, 0), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := portRollupPrices(t, "[[model]]\nprefix='"+tc.raw+"'\n"+tc.rules, "")
			view := rateApplicabilityView(t, p, []model.UsageEvent{rateApplicabilityEvent(tc.raw, stamp, tc.used)}, nil, aggregate.ByModel)
			rateApplicabilityAmounts(t, rateApplicabilityDetail(t, view), tc.cost, tc.total, tc.unknown, tc.est, tc.partial)
			rateApplicabilityAmounts(t, view.Totals, tc.cost, tc.total, tc.unknown, tc.est, tc.partial)
		})
	}
	p := portRollupPrices(t, "[[model]]\nprefix='priced'\ninput=1.0\n", "")
	for _, tc := range []struct {
		source, total, state string
		unknown              model.TokenCounts
	}{
		{"0", "0", "full", model.TokenCounts{}}, {"", "", "", portTokens(100_000, 0, 0, 0)},
	} {
		daily := portFeeRollup(t, "no-price-model", day, portTokens(100_000, 0, 0, 0), tc.source)
		view := rateApplicabilityView(t, p, nil, []aggregate.RollupContribution{daily}, aggregate.ByModel)
		g := rateApplicabilityDetail(t, view)
		rateApplicabilityAmounts(t, g, "0", tc.total, tc.unknown, false, !tc.unknown.Total().IsZero())
		if tc.source != "" && g.SourceCostState != tc.state {
			t.Fatalf("source amount has wrong provenance: %+v", g)
		}
	}
	p = portRollupPrices(t, "[[model]]\nprefix='free-model'\ninput=0.0\noutput=0.0\n[[model]]\nprefix='paid-model'\ninput=1.0\n", "")
	events := []model.UsageEvent{rateApplicabilityEvent("free-model", stamp, portTokens(m, 0, 0, 0)), rateApplicabilityEvent("paid-model", stamp, portTokens(m, 0, 0, 0))}
	daily := []aggregate.RollupContribution{portFeeRollup(t, "no-price-model", day, portTokens(500_000, 0, 0, 0), "")}
	for _, by := range []aggregate.GroupBy{aggregate.ByModel, aggregate.ByDay, aggregate.ByProject, aggregate.ByAgent} {
		view := rateApplicabilityView(t, p, events, daily, by)
		rateApplicabilityAmounts(t, view.Totals, "1", "1", portTokens(500_000, 0, 0, 0), true, true)
	}
}
