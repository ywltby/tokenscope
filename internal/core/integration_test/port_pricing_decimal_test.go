package integration_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
)

// decimal_pricing_contract.rs:243. Guard only after exact accumulation:
// changing either grouping or arrival order cannot affect acceptance.
func TestPortDecimalPriceOutputBoundDoesNotDependOnOrderOrGroup(t *testing.T) {
	price := pricing.New()
	for _, power := range []int{999, 1000} {
		var fees [3]decimal.Decimal
		for i, k := range []int{5, 5, 1} {
			v, err := decimal.ParseStored(fmt.Sprintf("%de%d", k, power))
			if err != nil {
				t.Fatal(err)
			}
			fees[i] = v
		}
		for _, order := range [][3]int{{0, 1, 2}, {1, 2, 0}, {2, 0, 1}} {
			var rows []aggregate.RollupContribution
			for _, i := range order {
				rows = append(rows, aggregate.RollupContribution{Day: "2026-08-03", SourceTZ: "UTC", App: model.ClaudeCode,
					Model: fmt.Sprintf("model-%d", i), Requests: 1, SourceCostUSD: &fees[i], Source: "synthetic"})
			}
			for _, by := range []aggregate.GroupBy{aggregate.ByDay, aggregate.ByModel} {
				got, err := aggregate.AggregateWithRollups(nil, rows, by, time.UTC, price)
				if power == 1000 {
					if err == nil {
						t.Fatalf("unrepresentable total accepted for order=%v and split=%s", order, by)
					}
				} else if err != nil || got.Totals.TotalCostUSD == nil || got.Totals.TotalCostUSD.String() != "1.1e1000" {
					t.Fatalf("valid exact total differs for order=%v and split=%s: %+v, %v", order, by, got.Totals, err)
				}
			}
		}
	}
}
