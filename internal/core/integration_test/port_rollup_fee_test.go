package integration_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
)

const portFeePrices = `[[model]]
prefix = "full-model"
input = 1.0
output = 2.0
cache_write = 0.0
cache_read = 0.5

[[model]]
prefix = "partial-model"
input = 1.0
output = 2.0

[[model]]
prefix = "free-model"
input = 0.0
output = 0.0
cache_write = 0.0
cache_read = 0.0
`

func portFeeRollup(t *testing.T, raw, day string, tok model.TokenCounts, fee string) aggregate.RollupContribution {
	t.Helper()
	r := aggregate.RollupContribution{Day: day, SourceTZ: "UTC", Model: raw, Source: "synthetic-source", App: model.ClaudeCode, Tokens: tok, Requests: 1}
	if fee != "" {
		value, err := decimal.ParseInput(fee)
		if err != nil {
			t.Fatal(err)
		}
		r.SourceCostUSD = &value
	}
	return r
}

func portFeeValue(v *decimal.Decimal) string {
	if v == nil {
		return ""
	}
	return v.String()
}

// rollup_fee_coverage.rs B1–B7 and the modeled free case. Static inputs
// come from the pinned fixtures. No quote or token total is used as its own oracle.
func TestPortRollupFeesAndModeledCostCoverOnlyTheirOwnTokens(t *testing.T) {
	prices := portRollupPrices(t, portFeePrices, "")
	const day = "2026-11-13"
	for _, tc := range []struct {
		name, key, fee, second string
		tokens, unknown        model.TokenCounts
		cost, source, total    string
		estimated              bool
	}{
		{"source_fee_without_candidate", "no-price-model", "7.25", "", portTokens(2_000_000, 0, 0, 0), portTokens(0, 0, 0, 0), "0", "7.25", "7.25", false},
		{"explicit_zero_fee", "no-price-model", "0.0", "", portTokens(500_000, 0, 0, 0), portTokens(0, 0, 0, 0), "0", "0", "0", false},
		{"fee_applies_only_to_provided_row", "no-price-model", "7.25", "2026-11-14", portTokens(1_000_000, 0, 0, 0), portTokens(800_000, 0, 0, 0), "0", "7.25", "7.25", false},
		{"applicable_price_without_source_fee", "full-model", "", "", portTokens(2_000_000, 0, 0, 0), portTokens(0, 0, 0, 0), "2", "", "2", true},
		{"partial_estimate_covers_input_not_cache_read", "partial-model", "", "", portTokens(1_000_000, 0, 0, 300_000), portTokens(0, 0, 0, 300_000), "1", "", "1", true},
		{"no_fee_or_candidate", "no-price-model", "", "", portTokens(900_000, 0, 0, 0), portTokens(900_000, 0, 0, 0), "0", "", "", false},
		{"source_fee_preempts_known_estimate", "full-model", "7.25", "", portTokens(2_000_000, 0, 0, 0), portTokens(0, 0, 0, 0), "0", "7.25", "7.25", false},
		{"zero_valued_valid_estimate_is_not_unknown", "free-model", "", "", portTokens(2_000_000, 0, 0, 0), portTokens(0, 0, 0, 0), "0", "", "0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rollups := []aggregate.RollupContribution{portFeeRollup(t, tc.key, day, tc.tokens, tc.fee)}
			wantTok, wantRows := tc.tokens.ToBig(), uint64(1)
			if tc.second != "" {
				rollups = append(rollups, portFeeRollup(t, tc.key, tc.second, portTokens(800_000, 0, 0, 0), ""))
				wantTok, wantRows = portTokens(1_800_000, 0, 0, 0).ToBig(), 2
			}
			actual, err := aggregate.AggregateWithRollups(nil, rollups, aggregate.ByModel, time.UTC, prices)
			if err != nil || len(actual.Groups) != 2 || actual.Groups[0].Key != strings.ReplaceAll(tc.key, "-", "") {
				t.Fatalf("aggregation: %+v %v", actual, err)
			}
			isUnknown := !tc.unknown.Total().IsZero()
			wantReason := ""
			if isUnknown {
				wantReason = "rollup_only"
			}
			for _, group := range []aggregate.Group{actual.Groups[0], actual.Totals} {
				if group.Requests != wantRows || !reflect.DeepEqual(group.Tokens, wantTok) ||
					!reflect.DeepEqual(group.UnknownTokens, tc.unknown.ToBig()) || group.UnknownPricing != isUnknown ||
					group.UnknownReason != wantReason || group.CostDetail != "rollup_only" || group.CostPartiallyUnknown != isUnknown ||
					group.HasEstimatedCost != tc.estimated || group.CostUSD.String() != tc.cost ||
					portFeeValue(group.SourceCostUSD) != tc.source || portFeeValue(group.TotalCostUSD) != tc.total {
					t.Fatalf("fee/estimate distinction: %+v, want modeled %s/source %q/total %q/unknown %+v", group, tc.cost, tc.source, tc.total, tc.unknown)
				}
			}
		})
	}
}

// rollup_fee_coverage.rs B8–B10: detail and rollup costs occupy independent
// lanes; request counts and four raw buckets are unaffected by fee choice.
func TestPortRollupFeeConservationAcrossDetailAndGroups(t *testing.T) {
	prices := portRollupPrices(t, portFeePrices, "")
	const day = "2026-11-13"
	event := model.UsageEvent{TS: portRollupStamp(t, "2026-11-14T00:00:00Z"), Agent: model.ClaudeCode, Model: "no-price-model", InputTokens: 1_000_000}
	covered := portFeeRollup(t, "covered-model", day, portTokens(2_000_000, 0, 0, 0), "7.25")
	views, err := aggregate.AggregateWithRollups([]model.UsageEvent{event}, []aggregate.RollupContribution{covered}, aggregate.ByAgent, time.UTC, prices)
	if err != nil || len(views.Groups) != 2 {
		t.Fatalf("mixed agent aggregation: %+v %v", views, err)
	}
	for _, g := range views.Groups {
		if g.Requests != 2 || g.Tokens.Input.String() != "3000000" || g.UnknownTokens.Input.String() != "1000000" ||
			!g.UnknownPricing || g.CostDetail != "mixed" || portFeeValue(g.SourceCostUSD) != "7.25" {
			t.Fatalf("source coverage was incorrectly shared with unknown detail: %+v", g)
		}
	}
	allBuckets := portTokens(1_000_000, 500_000, 31, 43)
	views, err = aggregate.AggregateWithRollups(nil, []aggregate.RollupContribution{portFeeRollup(t, "full-model", day, allBuckets, "3.5")}, aggregate.ByDay, time.UTC, prices)
	if err != nil || len(views.Groups) != 2 || views.Groups[0].Key != day {
		t.Fatalf("day aggregation: %+v %v", views, err)
	}
	for _, g := range views.Groups {
		if g.Requests != 1 || !reflect.DeepEqual(g.Tokens, allBuckets.ToBig()) || g.UnknownPricing || !g.UnknownTokens.Total().IsZero() || portFeeValue(g.SourceCostUSD) != "3.5" {
			t.Fatalf("fee coverage changed count/token lanes: %+v", g)
		}
	}
	event.Model, covered.Model = "full-model", "fee-model"
	views, err = aggregate.AggregateWithRollups([]model.UsageEvent{event}, []aggregate.RollupContribution{covered}, aggregate.ByModel, time.UTC, prices)
	if err != nil || len(views.Groups) != 3 || views.Groups[0].Key != "feemodel" || views.Groups[1].Key != "fullmodel" ||
		views.Groups[0].CostUSD.String() != "0" || portFeeValue(views.Groups[0].SourceCostUSD) != "7.25" ||
		views.Groups[1].CostUSD.String() != "1" || views.Groups[1].SourceCostUSD != nil {
		t.Fatalf("distinct group cost attribution: %+v %v", views, err)
	}
	total := views.Totals
	if total.CostUSD.String() != "1" || portFeeValue(total.SourceCostUSD) != "7.25" || portFeeValue(total.TotalCostUSD) != "8.25" ||
		total.UnknownPricing || !total.UnknownTokens.Total().IsZero() {
		t.Fatalf("distinct modeled and recorded cost must add exactly once: %+v", total)
	}
}

func TestPortRollupFeeDoesNotBorrowInventedRequestSizeOrTime(t *testing.T) {
	const day = "2026-11-13"
	const base = "[[model]]\nprefix='peak-model'\ninput=1.0\noutput=0.0\n"
	const segment = "[[model.segment]]\nmin_tokens=1000000\ninput=8.0\noutput=0.0\n"
	const schedule = "[[model.schedule]]\nlabel='peak'\ntimezone='UTC'\n[[model.schedule.period]]\n"
	p := portRollupPrices(t, base+segment+schedule+"start_time='08:00'\nend_time='12:00'\ninput=99.0\n", "")
	use := portTokens(2_000_000, 0, 0, 0)
	g := portRollupGroup(t, p, "peak-model", day, "UTC", use, 1)
	if !g.CostUSD.IsZero() || g.TotalCostUSD != nil || !g.UnknownPricing || g.UnknownTokens.Input.String() != "2000000" {
		t.Fatalf("rollup guessed a tier from the daily sum or UTC midnight: %+v", g)
	}
	portQuote(t, p, "peak-model", day+"T00:00:00Z", use, "16", true, false)

	p = portRollupPrices(t, base+schedule+"start_time='00:00'\nend_time='23:59'\ninput=99.0\n", "")
	use = portTokens(1_000_000, 0, 0, 0)
	portQuote(t, p, "peak-model", day+"T08:00:00Z", use, "99", true, false)
	quote := p.EstimateRollup("peak-model", use, nil, nil)
	if quote == nil || !quote.Cost.IsZero() || quote.Unknown != use || quote.Complete || quote.Matched == nil || quote.Matched.ScheduleLabel != nil {
		t.Fatalf("timestamp-less rollup selected one possible schedule: %+v", quote)
	}
}
