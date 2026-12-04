package controller_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
)

type queryCalls struct {
	mu     sync.Mutex
	trace  []string
	begins int
	expire bool
	hold   <-chan struct{}
}

func (f *queryCalls) QueryBegin(ctx context.Context, _ report.SummaryOptions, collect bool) (query.QueryHandle, error) {
	f.mu.Lock()
	f.begins++
	generation := uint64(f.begins)
	id := fmt.Sprint(generation)
	f.trace = append(f.trace, fmt.Sprintf("begin %s %v", id, collect))
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return query.QueryHandle{}, ctx.Err()
		}
	}
	return query.QueryHandle{QueryID: id, Generation: generation, PricingRevision: "p"}, nil
}

func (f *queryCalls) QuerySummary(_ context.Context, id string) (report.SummaryReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trace = append(f.trace, "summary "+id)
	return report.SummaryReport{QueryID: id, PricingRevision: "p"}, nil
}

func (f *queryCalls) QueryEvents(_ context.Context, id string, filter query.EventFilter) (query.EventList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cursor := "first"
	if filter.Before != nil {
		cursor = *filter.Before
	}
	f.trace = append(f.trace, "events "+id+" "+cursor)
	if filter.Before != nil && f.expire {
		return query.EventList{}, fmt.Errorf("cursor expired: %w", query.ErrQueryExpired)
	}
	return query.EventList{
		QueryID: id, PricingRevision: "p", Total: 3,
		Rows: []query.EventRow{{Cursor: fmt.Sprintf("%s:%d", id, len(f.trace))}},
	}, nil
}

func (f *queryCalls) Release(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trace = append(f.trace, "release "+id)
	return true
}

func (f *queryCalls) assertTrace(t *testing.T, expect ...string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.trace, expect) {
		t.Fatalf("query calls = %q, want %q", f.trace, expect)
	}
}

func awaitController(t *testing.T, done <-chan struct{}) {
	t.Helper()
	if done == nil {
		t.Fatal("expected background work")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("controller work did not settle")
	}
}

func TestExpiredQueryRecoversAsOneNewBatch(t *testing.T) {
	f := &queryCalls{expire: true}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	t.Cleanup(c.Close)
	awaitController(t, c.Refresh(controller.RefreshManual))
	awaitController(t, c.LoadMore())
	s := c.Snapshot()
	if !s.QueryExpired || s.EventsError == nil || s.Summary.QueryID != "1" || len(s.Events.Rows) != 1 {
		t.Fatalf("expiry lost current summary or error: %+v", s)
	}
	if c.LoadMore() != nil {
		t.Fatal("expired cursor was made usable again without rebuilding")
	}
	awaitController(t, c.RetryEvents())
	if c.RetryEvents() != nil {
		t.Fatal("already recovered error was allowed to retry")
	}
	s = c.Snapshot()
	if s.QueryExpired || s.SummaryError != nil || s.EventsError != nil || s.Summary.QueryID != "2" || s.Events.QueryID != "2" || len(s.Events.Rows) != 1 {
		t.Fatalf("new batch did not publish summary and fresh first page together: %+v", s)
	}
	f.assertTrace(t, "begin 1 true", "summary 1", "events 1 first", "events 1 1:3",
		"begin 2 false", "summary 2", "events 2 first", "release 1")
}

func TestHiddenRefreshCoalescesWithoutDroppingRetainedView(t *testing.T) {
	f := &queryCalls{}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	t.Cleanup(c.Close)
	awaitController(t, c.Refresh(controller.RefreshManual))
	c.SetSummaryVisible(false)
	c.SetHostVisible(false)
	for range 5 {
		if c.Refresh(controller.RefreshAuto) != nil {
			t.Fatal("hidden controller started refreshing")
		}
	}
	if c.Refresh(controller.RefreshManual) != nil || c.SetSummaryVisible(true) != nil {
		t.Fatal("work started while host was hidden")
	}
	if s := c.Snapshot(); !s.RefreshPending || s.Summary.QueryID != "1" {
		t.Fatalf("hidden view lost its last summary or refresh: %+v", s)
	}
	awaitController(t, c.SetHostVisible(true))
	if s := c.Snapshot(); s.RefreshPending || s.Summary.QueryID != "2" {
		t.Fatalf("one coalesced batch not installed: %+v", s)
	}
	f.assertTrace(t, "begin 1 true", "summary 1", "events 1 first",
		"begin 2 true", "summary 2", "events 2 first", "release 1")
}

func TestPagedQueryUsesRefreshHintInsteadOfDiscardingRows(t *testing.T) {
	f := &queryCalls{}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	t.Cleanup(c.Close)
	awaitController(t, c.Refresh(controller.RefreshManual))
	awaitController(t, c.LoadMore())
	if c.Refresh(controller.RefreshAuto) != nil {
		t.Fatal("auto refresh discarded user pagination")
	}
	s := c.Snapshot()
	if !s.RefreshHint || len(s.Events.Rows) != 2 || s.Events.QueryID != "1" {
		t.Fatalf("pagination/hint lost: %+v", s)
	}
	awaitController(t, c.Refresh(controller.RefreshManual))
	s = c.Snapshot()
	if s.RefreshHint || s.Events.QueryID != "2" || len(s.Events.Rows) != 1 {
		t.Fatalf("manual refresh did not replace protected batch: %+v", s)
	}
}

func TestQuerySelectionSupersedesInFlightBatch(t *testing.T) {
	hold := make(chan struct{})
	f := &queryCalls{hold: hold}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	t.Cleanup(c.Close)
	first := c.Refresh(controller.RefreshManual)
	project := "test-project"
	if c.SetQuery(controller.QuerySpec{Events: query.EventFilter{Project: &project}}) != nil {
		t.Fatal("second batch started without coalescing")
	}
	if s := c.Snapshot(); !s.Busy || !s.RefreshPending || s.Events.QueryID != "" {
		t.Fatalf("premature query publish: %+v", s)
	}
	close(hold)
	awaitController(t, first)
	s := c.Snapshot()
	if s.Busy || s.Summary.QueryID != "2" || s.Events.QueryID != "2" {
		t.Fatalf("stale batch replaced latest query: %+v", s)
	}
	f.assertTrace(t, "begin 1 true", "summary 1", "events 1 first", "release 1",
		"begin 2 false", "summary 2", "events 2 first")
}
