package views

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
)

type delayedDrill struct {
	usageFixture
	replies chan error
	begins  int
}

func (f *delayedDrill) QueryBegin(ctx context.Context, opts report.SummaryOptions, collect bool) (query.QueryHandle, error) {
	f.begins++
	return f.usageFixture.QueryBegin(ctx, opts, collect)
}

func (f *delayedDrill) QueryEvents(ctx context.Context, id string, filter query.EventFilter) (query.EventList, error) {
	if filter.Model == nil {
		return f.usageFixture.QueryEvents(ctx, id, filter)
	}
	select {
	case <-ctx.Done():
		return query.EventList{}, ctx.Err()
	case err := <-f.replies:
		if err != nil {
			return query.EventList{}, err
		}
	}
	return query.EventList{QueryID: id, PricingRevision: "p1", Total: 1, Rows: []query.EventRow{
		{Agent: model.DeepSeekHarness, Model: *filter.Model, TS: "2026-08-25", RowID: "selected"},
	}}, nil
}

func TestDashboardDrillPendingAndRetryAtDetailViewport(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", fail), func(t *testing.T) {
			f := &delayedDrill{replies: make(chan error, 1)}
			f.r = report.SummaryReport{QueryID: "frozen", PricingRevision: "p1", By: aggregate.ByModel,
				Groups: []aggregate.Group{{Key: "previous", Requests: 199}, {Key: "ox-alpha", Requests: 1}},
				Totals: aggregate.Group{Requests: 200}}
			for i := range 199 {
				f.events = append(f.events, query.EventRow{Agent: model.Codex, Model: "old-row", RowID: fmt.Sprint(i)})
			}
			f.events = append(f.events, query.EventRow{Agent: model.DeepSeekHarness, Model: "ox-alpha", RowID: "selected"})
			spec := controller.QuerySpec{Options: report.SummaryOptions{By: aggregate.ByModel}}
			c := controller.New(controller.Deps{Context: t.Context(), Query: f, Initial: spec})
			defer c.Close()
			<-c.Refresh(controller.RefreshFilter)
			v := readyRoot(t, &Business{Dashboard: c, Initial: spec})
			tt := newViewTester(v.Render, 1280, 820)
			tt.SetLocale("en")
			tt.Scroll(40, 700, 0, 4000)
			tt.Frame()
			r, ok := tt.AccessByRole(ui.RoleRow, "ox-alpha")
			if !ok || r.Offscreen {
				t.Fatal("model row unavailable")
			}
			present(t, tt, "old-row")
			tt.ClickAt(r.Bounds.X+32, r.Bounds.Y+r.Bounds.H/2)
			tt.Frame()
			checkPending := func() {
				t.Helper()
				status, ok := tt.AccessByRole(ui.RoleStatus, "Loading…")
				if !c.Snapshot().Busy || !ok || status.Offscreen || status.Bounds.Y <= r.Bounds.Y {
					t.Fatalf("no local loading feedback below the selected model: %+v", status.Bounds)
				}
				absent(t, tt, "old-row")
				absent(t, tt, "No request details for this selection")
			}
			checkPending()
			if fail {
				f.replies <- errors.New("synthetic failure")
				eventuallyFrame(t, tt, func() bool { return !c.Snapshot().Busy })
				tt.Frame()
				absent(t, tt, "old-row")
				var retried bool
				for _, n := range tt.AccessAll() {
					if n.Role == ui.RoleButton && n.Name == "Retry" && !n.Offscreen {
						tt.ClickAt(n.Bounds.X+n.Bounds.W/2, n.Bounds.Y+n.Bounds.H/2)
						retried = true
						break
					}
				}
				if !retried {
					t.Fatalf("no retry action at the failed details: %v", tt.Texts())
				}
				tt.Frame()
				checkPending()
			}
			f.replies <- nil
			eventuallyFrame(t, tt, func() bool { return !c.Snapshot().Busy })
			tt.Frame()
			if rows := dashboardColumn(t, tt, "Request details", 3); len(rows) != 1 || rows[0] != "ox-alpha" {
				t.Fatalf("completed drill has models %v", rows)
			}
			if f.begins != 1 {
				t.Fatalf("model drill opened %d queries", f.begins)
			}
		})
	}
}
