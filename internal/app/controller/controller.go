// Package controller owns application state and performs business calls off the
// native UI thread. Views consume published snapshots, not the files or DB.
package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
)

type QueryBackend interface {
	QueryBegin(context.Context, report.SummaryOptions, bool) (query.QueryHandle, error)
	QuerySummary(context.Context, string) (report.SummaryReport, error)
	QueryEvents(context.Context, string, query.EventFilter) (query.EventList, error)
	Release(string) bool
}

type QuerySpec struct {
	Options     report.SummaryOptions
	Events      query.EventFilter
	LegacyModel bool
}

type Deps struct {
	Context    context.Context
	Query      QueryBackend
	Initial    QuerySpec
	Invalidate func()
	// Published runs off the UI thread, only for accepted full queries.
	Published func(QuerySpec, query.QueryHandle, report.SummaryReport)
}

type RefreshKind uint8

const (
	refreshDetails RefreshKind = iota + 1
	RefreshAuto
	RefreshStartup
	RefreshFilter
	RefreshManual
)

// Dashboard is an immutable snapshot. Its reports and their slices must not be
// modified by the rendering code.
type Dashboard struct {
	Preview      *aggregate.Group
	Summary      report.SummaryReport
	Events       query.EventList
	Query        query.QueryHandle
	SummaryError error
	EventsError  error
	// SelectionPending stays true after a failed selection. The retained
	// rows still belong to the previous filter until a first page succeeds.
	SelectionPending bool
	Busy             bool
	LoadingMore      bool
	QueryExpired     bool
	RefreshPending   bool
}

type work struct {
	spec      QuerySpec
	selection uint64
	kind      RefreshKind
	id        string
	pricing   string
	before    string
	keepRows  int
}

type workResult struct {
	handle       query.QueryHandle
	summary      report.SummaryReport
	events       query.EventList
	reused       bool
	summaryError error
	eventsError  error
}

type Controller struct {
	mu             sync.Mutex
	ctx            context.Context
	cancel         context.CancelFunc
	query          QueryBackend
	invalidate     func()
	published      func(QuerySpec, query.QueryHandle, report.SummaryReport)
	closed         bool
	summaryVisible bool
	hostVisible    bool
	state          Dashboard
	firstPage      *Dashboard
	spec           QuerySpec
	selection      uint64
	liveSelection  uint64
	liveOptions    report.SummaryOptions
	failedAppend   bool
	cachedID       string
	reusable       bool
	pending        RefreshKind
	pendingClock   bool
	latest         uint64
	inFlight       chan struct{}
}

func New(d Deps) *Controller {
	if d.Context == nil {
		d.Context = context.Background()
	}
	ctx, cancel := context.WithCancel(d.Context)
	return &Controller{
		ctx: ctx, cancel: cancel, query: d.Query, invalidate: d.Invalidate, published: d.Published,
		spec: d.Initial, summaryVisible: true, hostVisible: true,
	}
}

func (c *Controller) Snapshot() Dashboard {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.state
	s.SelectionPending = c.selection != c.liveSelection
	if p := c.firstPage; p != nil {
		s.Query, s.Summary = p.Query, p.Summary
		s.Preview, s.Events, s.SelectionPending = nil, query.EventList{}, true
	}
	return s
}

// ShowPreview cannot provide a session, event filter or continuation cursor.
// Ignore slow disk reads once the user has changed the initial selection.
func (c *Controller) ShowPreview(totals aggregate.Group) {
	c.mu.Lock()
	if c.closed || c.selection != 0 || c.state.Query.QueryID != "" || !c.state.Busy {
		c.mu.Unlock()
		return
	}
	c.state.Preview = &totals
	c.mu.Unlock()
	c.changed()
}

// FinishStartup preserves the current page when the background scan only
// supplied source diagnostics. A newer query owns its own diagnostics.
func (c *Controller) FinishStartup(id string, scan *report.CollectionSnapshot, err error) {
	c.mu.Lock()
	if c.closed || c.state.Query.QueryID != id || !c.state.Summary.HistoryOnly || c.selection != c.liveSelection {
		c.mu.Unlock()
		return
	}
	if err != nil {
		c.state.SummaryError = err
		c.mu.Unlock()
		c.changed()
		return
	}
	if scan.Generation != c.state.Query.Generation {
		c.mu.Unlock()
		c.NotifyUsageUpdated(scan.Generation)
		return
	}
	if scan.PricingRevision != c.state.Query.PricingRevision {
		c.mu.Unlock()
		c.Refresh(RefreshAuto)
		return
	}
	c.state.Summary = c.state.Summary.WithSources(scan, c.spec.Options.Agent)
	c.mu.Unlock()
	c.changed()
}

func (c *Controller) Refresh(kind RefreshKind) <-chan struct{} {
	c.mu.Lock()
	c.queueLocked(kind)
	done := c.startLocked()
	c.mu.Unlock()
	c.changed()
	return done
}

func (c *Controller) SetQuery(spec QuerySpec) <-chan struct{} {
	c.mu.Lock()
	if c.spec.Options.DisabledApps != spec.Options.DisabledApps {
		// A stale result would expose hidden usage even if the replacement
		// query fails. Keep the old lease only until normal replacement.
		c.state = Dashboard{}
		c.failedAppend, c.reusable = false, false
	}
	c.spec = spec
	return c.selectLocked(RefreshFilter)
}

// SetEventFilter changes only the drilldown. The existing summary and
// pricing revision remain authoritative until a full refresh is requested.
func (c *Controller) SetEventFilter(filter query.EventFilter) <-chan struct{} {
	c.mu.Lock()
	c.spec.Events, c.spec.LegacyModel = filter, false
	return c.selectLocked(refreshDetails)
}

func (c *Controller) selectLocked(kind RefreshKind) <-chan struct{} {
	c.selection++
	c.firstPage = nil
	c.state.Preview = nil
	c.queueLocked(kind)
	done := c.startLocked()
	c.mu.Unlock()
	c.changed()
	return done
}

func (c *Controller) SetSummaryVisible(visible bool) <-chan struct{} {
	return c.setVisibility(&c.summaryVisible, visible)
}

func (c *Controller) SetHostVisible(visible bool) <-chan struct{} {
	return c.setVisibility(&c.hostVisible, visible)
}

func (c *Controller) setVisibility(field *bool, visible bool) <-chan struct{} {
	c.mu.Lock()
	*field = visible
	done := c.startLocked()
	c.mu.Unlock()
	c.changed()
	return done
}

// NotifyUsageUpdated only requests a refresh for a generation not already
// covered by the retained transaction, and coalesces while hidden or busy.
func (c *Controller) NotifyUsageUpdated(generation uint64) <-chan struct{} {
	c.mu.Lock()
	if generation <= c.latest || generation <= c.state.Query.Generation {
		c.mu.Unlock()
		return nil
	}
	c.latest = generation
	c.queueLocked(RefreshAuto)
	done := c.startLocked()
	c.mu.Unlock()
	c.changed()
	return done
}

// NotifyClockAdvanced requests a query-only refresh at a range boundary.
func (c *Controller) NotifyClockAdvanced() <-chan struct{} {
	c.mu.Lock()
	if c.closed || c.query == nil {
		c.mu.Unlock()
		return nil
	}
	c.pendingClock = true
	c.queueLocked(RefreshAuto)
	done := c.startLocked()
	c.mu.Unlock()
	c.changed()
	return done
}

func (c *Controller) LoadMore() <-chan struct{} {
	c.mu.Lock()
	done := c.appendLocked(false)
	c.mu.Unlock()
	if done != nil {
		c.changed()
	}
	return done
}

// RetryEvents retries a failed drill or continuation in its own session.
// Expiry requires one new transaction, summary and first page.
func (c *Controller) RetryEvents() <-chan struct{} {
	c.mu.Lock()
	if c.closed || c.inFlight != nil || (c.state.EventsError == nil && c.state.SummaryError == nil) {
		c.mu.Unlock()
		return nil
	}
	var done <-chan struct{}
	if c.failedAppend && !c.state.QueryExpired {
		done = c.appendLocked(true)
	} else {
		kind := RefreshFilter
		if c.reusable && c.selection != c.liveSelection {
			kind = refreshDetails
		}
		c.queueLocked(kind)
		done = c.startLocked()
	}
	c.mu.Unlock()
	c.changed()
	return done
}

func (c *Controller) queueLocked(kind RefreshKind) {
	if c.closed || c.query == nil {
		return
	}
	if kind > c.pending {
		c.pending = kind
	}
	c.state.RefreshPending = c.pending != 0
}

func (c *Controller) nextLocked() (work, bool) {
	if c.closed || c.pending == 0 || !c.summaryVisible || !c.hostVisible {
		return work{}, false
	}
	kind := c.pending
	c.pending, c.state.RefreshPending = 0, false
	clock := c.pendingClock
	c.pendingClock = false
	w := work{spec: c.spec, selection: c.selection, kind: kind}
	if kind == RefreshAuto && c.selection == c.liveSelection {
		// Carry the depth, never the cursor, across snapshots. LoadMore may
		// have finished while this refresh was queued.
		w.keepRows = len(c.state.Events.Rows)
	}
	// Compare with the last published batch, not a superseded click. The
	// report service still verifies the generation, sources and prices.
	prev, next := c.liveOptions, w.spec.Options
	if kind == RefreshFilter && c.cachedID != "" && !clock && !c.state.QueryExpired &&
		c.latest <= c.state.Query.Generation && c.state.SummaryError == nil && c.state.EventsError == nil &&
		prev.DisabledApps == next.DisabledApps && prev.By != next.By && prev.Rollups == next.Rollups && prev.AsOf.Equal(next.AsOf) &&
		reflect.DeepEqual(prev.Range, next.Range) && reflect.DeepEqual(prev.Agent, next.Agent) && reflect.DeepEqual(prev.Timezone, next.Timezone) {
		gen := c.state.Query.Generation
		w.spec.Options.RegroupFrom = &gen
	}
	if kind == RefreshAuto && !clock && c.latest > c.state.Query.Generation {
		w.spec.Options.CollectedGeneration = c.latest
	}
	// A superseded full refresh may have changed the scope or prices.
	// Only a successful batch can make its replacement reusable.
	c.reusable = kind == refreshDetails && c.reusable && !c.state.QueryExpired
	if c.reusable {
		w.id, w.pricing = c.cachedID, c.state.Query.PricingRevision
	}
	c.state.Busy, c.state.LoadingMore = true, false
	c.state.SummaryError, c.state.EventsError = nil, nil
	c.failedAppend = false
	return w, true
}

func (c *Controller) startLocked() <-chan struct{} {
	if c.inFlight != nil {
		return nil
	}
	w, ok := c.nextLocked()
	if !ok {
		return nil
	}
	return c.dispatchLocked(w)
}

func (c *Controller) appendLocked(isRetry bool) <-chan struct{} {
	s := &c.state
	if c.closed || !c.summaryVisible || !c.hostVisible || c.inFlight != nil ||
		c.pending != 0 || c.selection != c.liveSelection || s.QueryExpired || c.cachedID == "" ||
		s.SummaryError != nil || (!isRetry && s.EventsError != nil) || len(s.Events.Rows) == 0 ||
		uint64(len(s.Events.Rows)) >= s.Events.Total {
		return nil
	}
	before := s.Events.Rows[len(s.Events.Rows)-1].Cursor
	if before == "" {
		return nil
	}
	s.Busy, s.LoadingMore, s.EventsError = true, true, nil
	return c.dispatchLocked(work{
		spec: c.spec, selection: c.selection,
		id: c.cachedID, pricing: s.Query.PricingRevision, before: before,
	})
}

func (c *Controller) dispatchLocked(first work) <-chan struct{} {
	done := make(chan struct{})
	c.inFlight = done
	go c.run(first, done)
	return done
}

func (c *Controller) run(w work, done chan struct{}) {
	defer close(done)
	for {
		r := c.queryWork(w)
		c.mu.Lock()
		release := c.applyLocked(w, r)
		publish := c.published != nil && r.handle.QueryID != "" && c.cachedID == r.handle.QueryID && !c.closed
		next, again := c.nextLocked()
		if !again {
			c.inFlight = nil
			c.state.Busy, c.state.LoadingMore = false, false
		}
		c.mu.Unlock()
		if release != "" {
			c.query.Release(release)
		}
		c.changed()
		if publish {
			c.published(w.spec, r.handle, r.summary)
		}
		if !again {
			return
		}
		w = next
	}
}

func (c *Controller) queryWork(w work) (r workResult) {
	f := w.spec.Events
	f.Before = nil
	if w.id != "" {
		if w.before != "" {
			f.Before = &w.before
		}
		r.events, r.eventsError = c.query.QueryEvents(c.ctx, w.id, f)
		if r.eventsError == nil && (r.events.QueryID != w.id || r.events.PricingRevision != w.pricing) {
			r.eventsError = query.ErrQueryExpired
		}
		// An expired first page has no cursor or rows to preserve. Rebuild
		// once. A continuation must still surface expiry for explicit retry.
		if w.before != "" || !errors.Is(r.eventsError, query.ErrQueryExpired) {
			r.reused = true
			return
		}
		r = workResult{}
	}

	if w.kind == RefreshStartup {
		w.spec.Options.Trigger = report.Startup
	} else if w.kind == RefreshAuto {
		w.spec.Options.Trigger = report.Auto
	}
	r.handle, r.summaryError = c.query.QueryBegin(c.ctx, w.spec.Options, w.kind == RefreshManual)
	if r.summaryError != nil {
		return
	}
	id := r.handle.QueryID
	r.summary, r.summaryError = c.query.QuerySummary(c.ctx, id)
	if r.summaryError == nil && r.summary.QueryID == id && r.summary.PricingRevision == r.handle.PricingRevision {
		// The first page can still be resolving a saved drill. Display the
		// matching chart immediately, without lending an unfinished query
		// to pagination or pairing it with the previous selection's rows.
		c.mu.Lock()
		show := !c.closed && w.selection == c.selection && (c.cachedID == "" || c.liveSelection != w.selection)
		if show {
			c.firstPage = &Dashboard{Query: r.handle, Summary: r.summary}
		}
		c.mu.Unlock()
		if show {
			c.changed()
		}
	}
	if f.Limit != nil && w.keepRows > *f.Limit {
		f.Limit = &w.keepRows
	}
	legacy, ok := c.query.(interface {
		QueryEventsWithLegacyModel(context.Context, string, query.EventFilter) (query.EventList, error)
	})
	if w.spec.LegacyModel && f.Model != nil && ok {
		r.events, r.eventsError = legacy.QueryEventsWithLegacyModel(c.ctx, id, f)
	} else {
		r.events, r.eventsError = c.query.QueryEvents(c.ctx, id, f)
	}
	if (r.summaryError == nil && (r.summary.QueryID != id || r.summary.PricingRevision != r.handle.PricingRevision)) ||
		(r.eventsError == nil && (r.events.QueryID != id || r.events.PricingRevision != r.handle.PricingRevision)) {
		r.eventsError = query.ErrQueryExpired
	}
	if r.eventsError == nil && r.summaryError == nil && len(r.events.Rows) < w.keepRows {
		r.eventsError = c.restorePages(f, &r.events, w.keepRows)
	}
	return
}

// A query caps each page even when a larger limit was requested. Finish
// reading the previously loaded prefix before publishing any of this batch.
func (c *Controller) restorePages(f query.EventFilter, events *query.EventList, depth int) error {
	if m := events.ModelFilterMigration; m != nil {
		f.Model = m.To
	}
	for len(events.Rows) < depth && uint64(len(events.Rows)) < events.Total {
		if len(events.Rows) == 0 {
			return query.ErrQueryExpired
		}
		cursor := events.Rows[len(events.Rows)-1].Cursor
		if cursor == "" {
			return query.ErrQueryExpired
		}
		remaining := depth - len(events.Rows)
		f.Before, f.Limit = &cursor, &remaining
		page, err := c.query.QueryEvents(c.ctx, events.QueryID, f)
		if err != nil {
			return err
		}
		if page.QueryID != events.QueryID || page.PricingRevision != events.PricingRevision ||
			page.Total != events.Total || len(page.Rows) == 0 || page.Rows[len(page.Rows)-1].Cursor == cursor {
			return query.ErrQueryExpired
		}
		events.Rows = append(events.Rows, page.Rows...)
	}
	return nil
}

func (c *Controller) applyLocked(w work, r workResult) (release string) {
	c.firstPage = nil
	if c.closed || w.selection != c.selection {
		return r.handle.QueryID
	}
	s := &c.state
	s.Preview = nil
	s.SummaryError, s.EventsError = r.summaryError, r.eventsError
	s.QueryExpired = errors.Is(r.summaryError, query.ErrQueryExpired) || errors.Is(r.eventsError, query.ErrQueryExpired)
	c.failedAppend = w.before != "" && r.eventsError != nil
	if w.before != "" {
		if r.eventsError == nil {
			r.events.Rows = append(slices.Clone(s.Events.Rows), r.events.Rows...)
			s.Events = r.events
		}
		return ""
	}
	if r.summaryError != nil || r.eventsError != nil {
		c.reusable = r.reused && !s.QueryExpired
		return r.handle.QueryID
	}
	c.liveSelection = w.selection
	s.Events = r.events
	if r.reused {
		return ""
	}
	release = c.cachedID
	c.cachedID, c.reusable = r.handle.QueryID, true
	c.liveOptions = w.spec.Options
	s.Query, s.Summary = r.handle, r.summary
	if migration := r.events.ModelFilterMigration; c.spec.LegacyModel && migration != nil {
		c.spec.Events.Model = migration.To
		c.spec.LegacyModel = false
	}
	if c.pending == RefreshAuto && !c.pendingClock && c.latest != 0 && c.latest <= r.handle.Generation {
		c.pending, s.RefreshPending = 0, false
	}
	return release
}

func (c *Controller) Close() {
	c.mu.Lock()
	c.closed = true
	c.firstPage = nil
	c.pending, c.state.RefreshPending = 0, false
	id := c.cachedID
	c.cachedID = ""
	c.cancel()
	c.mu.Unlock()
	if id != "" {
		c.query.Release(id)
	}
}

func (c *Controller) changed() {
	if c.invalidate != nil {
		c.invalidate()
	}
}
