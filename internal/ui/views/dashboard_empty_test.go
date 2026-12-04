package views

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
)

func TestDashboardEmptyAndUnknownAreDifferent(t *testing.T) {
	unknown := aggregate.Group{Key: "unknown-model", UnknownPricing: true, CostPartiallyUnknown: true, Requests: 1,
		Tokens:        model.BigTokenCounts{Input: bigint.FromUint64(7)},
		UnknownTokens: model.BigTokenCounts{Input: bigint.FromUint64(7)}}
	for _, tc := range []struct {
		title, wanted, excluded string
		groups                  []aggregate.Group
		total                   aggregate.Group
	}{
		{"empty", "No usage in this range", "Unknown", nil, aggregate.Group{}},
		{"unpriced", "Unknown", "No usage in this range", []aggregate.Group{unknown}, unknown},
	} {
		t.Run(tc.title, func(t *testing.T) {
			f := &usageFixture{r: report.SummaryReport{QueryID: "frozen", PricingRevision: "p1", By: aggregate.ByModel, Groups: tc.groups, Totals: tc.total}}
			con := controller.New(controller.Deps{Context: t.Context(), Query: f})
			defer con.Close()
			<-con.Refresh(controller.RefreshFilter)
			tt := newViewTester(readyRoot(t, &Business{Dashboard: con}).Render, 980, 620)
			tt.SetLocale("en")
			present(t, tt, tc.wanted)
			absent(t, tt, tc.excluded)
		})
	}
}
