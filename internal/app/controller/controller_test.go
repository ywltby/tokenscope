package controller_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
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

type slowFirstPage struct {
	queryCalls
	entered, resume chan struct{}
}

func (f *slowFirstPage) QueryEvents(ctx context.Context, id string, filter query.EventFilter) (query.EventList, error) {
	if id == "1" {
		close(f.entered)
		select {
		case <-f.resume:
		case <-ctx.Done():
			return query.EventList{}, ctx.Err()
		}
	}
	return f.queryCalls.QueryEvents(ctx, id, filter)
}

func TestDisabledAppsInvalidatePagedAndPendingData(t *testing.T) {
	f := &queryCalls{}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	defer c.Close()
	awaitController(t, c.Refresh(controller.RefreshStartup))
	awaitController(t, c.LoadMore())
	if got := len(c.Snapshot().Events.Rows); got != 2 {
		t.Fatalf("initial rows %d", got)
	}
	hold := make(chan struct{})
	f.hold = hold
	done := c.Refresh(controller.RefreshManual)
	spec := controller.QuerySpec{}
	spec.Options.DisabledApps.Set(model.Codex, true)
	c.SetQuery(spec)
	before := c.Snapshot()
	close(hold)
	awaitController(t, done)
	if before.Query.QueryID != "" || before.Summary.QueryID != "" || len(before.Events.Rows) != 0 || before.Preview != nil {
		t.Fatalf("displaying stale results during source change: %+v", before)
	}
	after := c.Snapshot()
	if after.Query.QueryID != "3" || after.Events.QueryID != "3" || len(after.Events.Rows) != 1 || after.RefreshHint {
		t.Fatalf("late result from stale scope or wrong page: %+v", after)
	}
}

func TestSummaryBeforeFirstPage(t *testing.T) {
	f := &slowFirstPage{entered: make(chan struct{}), resume: make(chan struct{})}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	defer c.Close()
	done := c.Refresh(controller.RefreshStartup)
	awaitController(t, f.entered)
	d := c.Snapshot()
	if d.Query.QueryID != "1" || d.Summary.QueryID != "1" || !d.Busy || !d.SelectionPending || d.Events.QueryID != "" {
		t.Fatalf("summary blocked on first page: query=%s summary=%s", d.Query.QueryID, d.Summary.QueryID)
	}
	c.SetQuery(controller.QuerySpec{Options: report.SummaryOptions{By: aggregate.ByProject}})
	if c.Snapshot().Query.QueryID == "1" {
		t.Fatal("superseded summary still visible")
	}
	close(f.resume)
	awaitController(t, done)
	if d = c.Snapshot(); d.Summary.QueryID != "2" || d.Events.QueryID != "2" || d.SelectionPending {
		t.Fatal("stale page replaced latest selection")
	}
}

func TestRegroupReusesCompletedScanOnlyForSameFilters(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	source := filepath.Join(root, "profile")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	tracker := collectionstatus.New()
	service := report.NewService(report.ServiceConfig{Tracker: tracker, Queries: query.Config{PrecomputeGroups: true}})
	defer service.Close()
	spec := controller.QuerySpec{Options: report.SummaryOptions{
		DataDir: filepath.Join(root, "state"), By: aggregate.ByModel,
		SourcePlans: []report.SourcePlan{{Agent: model.AntigravityCLI, Root: source}},
	}}
	c := controller.New(controller.Deps{Context: t.Context(), Query: service, Initial: spec})
	defer c.Close()
	var previous string
	check := func(done <-chan struct{}, rounds uint64) {
		t.Helper()
		awaitController(t, done)
		s := c.Snapshot()
		if s.SummaryError != nil || s.EventsError != nil || s.Query.QueryID == previous {
			t.Fatalf("expected fresh query, got %q, %v / %v", s.Query.QueryID, s.SummaryError, s.EventsError)
		}
		previous = s.Query.QueryID
		if status := tracker.Snapshot(); status.RunID != rounds || status.Phase != collectionstatus.Succeeded {
			t.Fatalf("scan count = %d, want %d, phase %v", status.RunID, rounds, status.Phase)
		}
	}
	check(c.Refresh(controller.RefreshManual), 1)
	spec.Options.By = aggregate.ByProject
	check(c.SetQuery(spec), 1)
	spec.Options.By = aggregate.ByAgent
	days := uint32(7)
	spec.Options.Range.Days = &days
	check(c.SetQuery(spec), 2)
	spec.Options.By = aggregate.ByDay
	check(c.SetQuery(spec), 2)
	check(c.Refresh(controller.RefreshManual), 3)
	check(c.Refresh(controller.RefreshAuto), 4)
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

func TestStartupPreviewCannotFollowANewSelection(t *testing.T) {
	hold := make(chan struct{})
	c := controller.New(controller.Deps{Context: t.Context(), Query: &queryCalls{hold: hold}})
	defer c.Close()
	done := c.Refresh(controller.RefreshStartup)
	c.ShowPreview(aggregate.Group{Requests: 7})
	if d := c.Snapshot(); d.Preview == nil || d.Query.QueryID != "" || c.LoadMore() != nil {
		t.Fatal("the temporary total must not supply a live page")
	}
	c.SetQuery(controller.QuerySpec{Options: report.SummaryOptions{By: aggregate.ByModel}})
	c.ShowPreview(aggregate.Group{Requests: 8})
	if d := c.Snapshot(); d.Preview != nil || !d.SelectionPending {
		t.Fatal("late preview leaked into the new selection")
	}
	close(hold)
	awaitController(t, done)
	if d := c.Snapshot(); d.Preview != nil || d.Query.QueryID != "2" {
		t.Fatalf("did not publish latest query: %+v", d)
	}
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

type blockedContinuation struct {
	queryCalls
	started chan struct{}
	result  chan error
}

func (f *blockedContinuation) QueryEvents(ctx context.Context, id string, filter query.EventFilter) (query.EventList, error) {
	if filter.Before != nil && f.started != nil {
		close(f.started)
		f.started = nil
		select {
		case err := <-f.result:
			return query.EventList{}, err
		case <-ctx.Done():
			return query.EventList{}, ctx.Err()
		}
	}
	return f.queryCalls.QueryEvents(ctx, id, filter)
}

func TestFailedFirstContinuationKeepsRetryAcrossAutoRefresh(t *testing.T) {
	for _, clock := range []bool{false, true} {
		for _, failure := range []error{errors.New("read interrupted"), query.ErrQueryExpired} {
			expired := errors.Is(failure, query.ErrQueryExpired)
			t.Run(fmt.Sprintf("clock=%t/expired=%t", clock, expired), func(t *testing.T) {
				started := make(chan struct{})
				f := &blockedContinuation{started: started, result: make(chan error, 1)}
				c := controller.New(controller.Deps{Context: t.Context(), Query: f})
				t.Cleanup(c.Close)
				awaitController(t, c.Refresh(controller.RefreshFilter))
				initial := c.Snapshot()
				work := c.LoadMore()
				awaitController(t, started)
				if clock {
					c.NotifyClockAdvanced()
				} else {
					c.NotifyUsageUpdated(2)
				}
				f.result <- failure
				awaitController(t, work)
				s := c.Snapshot()
				if !errors.Is(s.EventsError, failure) || s.QueryExpired != expired || !s.RefreshHint || s.ClockHint != clock ||
					s.Query.QueryID != "1" || s.Events.QueryID != "1" || len(s.Events.Rows) != 1 ||
					s.Events.Rows[0].Cursor != initial.Events.Rows[0].Cursor || s.Busy || s.RefreshPending {
					t.Fatalf("continuation error lost: query=%s err=%v hint=%t clock=%t", s.Query.QueryID, s.EventsError, s.RefreshHint, s.ClockHint)
				}
				if c.LoadMore() != nil || c.NotifyUsageUpdated(3) != nil {
					t.Fatal("failed continuation must wait for an explicit action")
				}
				awaitController(t, c.RetryEvents())
				s = c.Snapshot()
				if s.EventsError != nil || s.QueryExpired {
					t.Fatal("explicit retry did not recover")
				}
				if expired {
					if s.Query.QueryID != "2" || len(s.Events.Rows) != 1 || s.RefreshHint {
						t.Fatal("expired cursor must restart from a fresh first page")
					}
					return
				}
				f.assertTrace(t, "begin 1 false", "summary 1", "events 1 first", "events 1 "+initial.Events.Rows[0].Cursor)
				if len(s.Events.Rows) != 2 || !s.RefreshHint {
					t.Fatal("retry must append within the retained query and preserve the hint")
				}
				awaitController(t, c.Refresh(controller.RefreshManual))
				if s := c.Snapshot(); s.Query.QueryID != "2" || s.RefreshHint || len(s.Events.Rows) != 1 {
					t.Fatal("manual refresh did not replace the paged view")
				}
			})
		}
	}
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
