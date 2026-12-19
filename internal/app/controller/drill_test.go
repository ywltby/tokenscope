package controller_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/query"
)

type drillBackend struct {
	queryCalls
	holdDrill chan struct{}
	started   chan struct{}
}

func (f *drillBackend) QueryEvents(ctx context.Context, id string, filter query.EventFilter) (query.EventList, error) {
	page, err := f.queryCalls.QueryEvents(ctx, id, filter)
	if filter.Model == nil {
		return page, err
	}
	switch *filter.Model {
	case "slow":
		close(f.started)
		select {
		case <-ctx.Done():
			return query.EventList{}, ctx.Err()
		case <-f.holdDrill:
		}
	case "expired":
		if id == "1" {
			return query.EventList{}, query.ErrQueryExpired
		}
	case "failed":
		return query.EventList{}, errors.New("unavailable")
	}
	page.Rows[0].Model = *filter.Model
	return page, err
}

func TestDrillReusesSummaryAndReplacesRowsAcrossPagingAndClear(t *testing.T) {
	f := &drillBackend{holdDrill: make(chan struct{}), started: make(chan struct{})}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	defer c.Close()
	awaitController(t, c.Refresh(controller.RefreshFilter))
	awaitController(t, c.LoadMore())
	slow, latest := "slow", "ox-alpha"
	done := c.SetEventFilter(query.EventFilter{Model: &slow})
	select {
	case <-f.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first drill not started")
	}
	if c.SetEventFilter(query.EventFilter{Model: &latest}) != nil || c.LoadMore() != nil || !c.Snapshot().SelectionPending {
		t.Fatal("overlapping drills did not coalesce")
	}
	close(f.holdDrill)
	awaitController(t, done)
	if s := c.Snapshot(); s.SelectionPending || s.LoadingMore || len(s.Events.Rows) != 1 || s.Events.Rows[0].Model != latest {
		t.Fatalf("wrong drill result: %+v", s)
	}
	awaitController(t, c.LoadMore())
	if s := c.Snapshot(); len(s.Events.Rows) != 2 || s.Events.Rows[1].Model != latest {
		t.Fatalf("continuation lost the latest filter: %+v", s)
	}
	awaitController(t, c.SetEventFilter(query.EventFilter{}))
	if s := c.Snapshot(); s.SelectionPending || s.Events.QueryID != "1" || len(s.Events.Rows) != 1 || s.Events.Rows[0].Model != "" {
		t.Fatalf("clearing retained filtered rows: %+v", s)
	}
	f.assertTrace(t, "begin 1 false", "summary 1", "events 1 first", "events 1 1:3",
		"events 1 first", "events 1 first", "events 1 1:6", "events 1 first")
}

func TestDrillExpiredFirstPageRebuildsOnceAndFailureStaysPending(t *testing.T) {
	f := &drillBackend{}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	defer c.Close()
	awaitController(t, c.Refresh(controller.RefreshFilter))
	expired, failed := "expired", "failed"
	awaitController(t, c.SetEventFilter(query.EventFilter{Model: &expired}))
	if s := c.Snapshot(); s.QueryExpired || s.SelectionPending || s.Query.QueryID != "2" || s.Events.QueryID != "2" || s.Events.Rows[0].Model != expired {
		t.Fatalf("expired drill failed to replace the batch: %+v", s)
	}
	f.assertTrace(t, "begin 1 false", "summary 1", "events 1 first", "events 1 first",
		"begin 2 false", "summary 2", "events 2 first", "release 1")
	awaitController(t, c.SetEventFilter(query.EventFilter{Model: &failed}))
	if s := c.Snapshot(); s.EventsError == nil || !s.SelectionPending || s.Busy || c.LoadMore() != nil {
		t.Fatalf("failed drill published stale details: %+v", s)
	}
}

func TestDrillCannotBypassPendingScopeOrRefresh(t *testing.T) {
	for _, mode := range []string{"scope", "manual", "auto", "hint"} {
		t.Run(mode, func(t *testing.T) {
			f := &drillBackend{}
			c := controller.New(controller.Deps{Context: t.Context(), Query: f})
			defer c.Close()
			awaitController(t, c.Refresh(controller.RefreshFilter))
			awaitController(t, c.LoadMore())
			if mode == "hint" {
				c.NotifyClockAdvanced()
			}
			c.SetSummaryVisible(false)
			switch mode {
			case "scope":
				c.SetQuery(controller.QuerySpec{})
			case "manual":
				c.Refresh(controller.RefreshManual)
			case "auto":
				c.NotifyUsageUpdated(2)
			}
			name := "ox-alpha"
			c.SetEventFilter(query.EventFilter{Model: &name})
			awaitController(t, c.SetSummaryVisible(true))
			if s := c.Snapshot(); s.Query.QueryID != "2" || s.Events.QueryID != "2" || s.SelectionPending || s.RefreshHint {
				t.Fatalf("reused invalidated summary: %+v", s)
			}
		})
	}
}
