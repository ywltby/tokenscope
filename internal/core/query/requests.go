package query

import (
	"context"
	"strconv"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// A session stays a single, updateable fact in history. The frozen timeline
// references individual responses without copying the session for each one.
type requestRef struct {
	parent *history.QueryEvent
	offset int
}

type sessionBalance struct {
	event      aggregate.Event
	unassigned bool
}

type requestIndex struct {
	rows              []requestRef
	countOnly         []requestRef
	balances          []sessionBalance
	withoutTranscript []aggregate.Event
	charge            retained
}

func (s *Snapshot) indexRequests(ctx context.Context) error {
	apps := s.prepared.apps()
	var ids []int64
	for _, app := range []model.AgentKind{model.Qoder, model.QoderCN} {
		if !apps.Includes(app) {
			continue
		}
		// A response can be inside the selected range even when the last
		// session update is outside it. Apply time bounds after expansion.
		if err := s.prepared.Read.StreamQueryRows(ctx, history.RowWindow{App: &app}, func(row history.QueryRow) error {
			ids = append(ids, row.ID)
			return nil
		}); err != nil {
			return err
		}
	}
	if len(ids) == 0 {
		return nil
	}
	s.requests = &requestIndex{}
	for len(ids) > 0 {
		n := min(pageBatch, len(ids))
		items, err := s.prepared.Read.FetchQueryEvents(ctx, ids[:n])
		if err != nil {
			return err
		}
		for i := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			s.indexSession(items[i])
		}
		ids = ids[n:]
	}
	q := s.requests
	q.charge.slice(cap(q.rows), unsafe.Sizeof(requestRef{}))
	q.charge.slice(cap(q.countOnly), unsafe.Sizeof(requestRef{}))
	q.charge.slice(cap(q.balances), unsafe.Sizeof(sessionBalance{}))
	q.charge.slice(cap(q.withoutTranscript), unsafe.Sizeof(aggregate.Event{}))
	return ctx.Err()
}

func (s *Snapshot) indexSession(item history.QueryEvent) {
	q, e := s.requests, item.Event
	inRange := s.Range().Kind() == "" || s.Range().Match(e.TS)
	rest := aggregate.Event{Agent: e.Agent, TS: e.TS, Model: e.Model, ModelMissing: e.ModelMissing, Project: e.Project}
	usage := e.SessionUsage
	if usage == nil {
		if inRange {
			// Keep the existing minimum request count in the summary only.
			// A ledger without response evidence is not a request row.
			rest.ObservedRequests, rest.Tokens = e.ObservedRequests, e.TokenCounts()
			q.withoutTranscript = append(q.withoutTranscript, rest)
			q.charge.add(len(e.Model), len(e.Project))
		}
		return
	}
	if inRange && usage.Remainder != (model.TokenCounts{}) {
		rest.Tokens = usage.Remainder
		q.balances = append(q.balances, sessionBalance{rest, len(usage.Models) > 1})
		q.charge.add(len(e.Model), len(e.Project))
	}
	retainedSession := false
	for pos, r := range usage.Rows {
		ts := r.TS
		if ts.IsZero() {
			ts = e.TS
		}
		if s.Range().Kind() != "" && !s.Range().Match(ts) {
			continue
		}
		retainedSession = true
		ref := requestRef{&item, pos}
		// Keep the request's date and model for aggregation, but never let
		// an empty row consume a page slot or enter a drill-down index.
		if r.Prompt == 0 && (!r.Known || r.Counts() == (model.TokenCounts{})) {
			q.countOnly = append(q.countOnly, ref)
			continue
		}
		q.rows = append(q.rows, ref)
		// SQLite history keys are positive. Negative slots are private to
		// this query and never cross the storage or cursor boundary.
		s.rows = append(s.rows, rowIndex{QueryRow: history.QueryRow{ID: -int64(len(q.rows)), TS: ts, RecordID: e.RecordID}})
	}
	if !retainedSession {
		return
	}
	q.charge.add(int(unsafe.Sizeof(item)), int(unsafe.Sizeof(*usage)), len(e.Model), len(e.Project), len(e.SessionID), len(e.RecordID))
	for _, cwd := range []*string{e.SessionInitialCWD, e.EventCWD} {
		if cwd != nil {
			q.charge.add(len(*cwd), int(unsafe.Sizeof(*cwd)))
		}
	}
	q.charge.slice(cap(usage.Rows), unsafe.Sizeof(model.SessionRequest{}))
	q.charge.slice(cap(usage.Models), unsafe.Sizeof(model.ModelUsage{}))
	for _, r := range usage.Rows {
		q.charge.add(len(r.Model))
	}
}

func (s *Snapshot) visitCountOnly(ctx context.Context, visit func(model.UsageEvent) error) error {
	if s.requests == nil {
		return nil
	}
	for _, ref := range s.requests.countOnly {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(ref.event().Event); err != nil {
			return err
		}
	}
	return nil
}

func (ref requestRef) event() history.QueryEvent {
	item := *ref.parent
	e := &item.Event
	usage := e.SessionUsage
	r := usage.Rows[ref.offset]
	if !r.TS.IsZero() {
		e.TS = r.TS
	}
	e.ObservedRequests = 1
	if len(usage.Models) > 1 || r.Model != "" {
		e.Model = r.Model
	}
	e.ModelMissing = e.ModelMissing || !r.Known || e.Model == ""
	e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens = r.Input, r.Output, r.Write, r.Read
	e.SessionUsage = nil
	e.PartialUsage = !r.Known && len(usage.Models) > 1
	return item
}

func (ref requestRef) formatRow(row *EventRow) {
	r := ref.parent.Event.SessionUsage.Rows[ref.offset]
	row.RowID = "event:" + strconv.FormatInt(ref.parent.ID, 10) + ":request:" + strconv.Itoa(ref.offset)
	if r.TS.IsZero() {
		row.TS = "—"
	}
	if !r.Known {
		row.PartialUsage = true
		row.Prompt = r.Prompt
	}
}

type readEvents func(context.Context, []int64) ([]history.QueryEvent, error)

// Keep ordinary SQL paging intact, and splice response facts into the same
// ordered batch for the table, grouping and filtered pagination.
func (s *Snapshot) readEvents(ctx context.Context, ids []int64, fetch readEvents) ([]history.QueryEvent, error) {
	if s.requests == nil {
		return fetch(ctx, ids)
	}
	var stored []int64
	for i, id := range ids {
		if id < 0 {
			if stored == nil {
				stored = make([]int64, i, len(ids))
				copy(stored, ids[:i])
			}
		} else if stored != nil {
			stored = append(stored, id)
		}
	}
	if stored == nil {
		return fetch(ctx, ids)
	}
	out, err := fetch(ctx, stored)
	if err != nil {
		return nil, err
	}
	rows := make([]history.QueryEvent, len(ids))
	for i, id := range ids {
		if id < 0 {
			rows[i] = s.requests.rows[-id-1].event()
		} else {
			rows[i], out = out[0], out[1:]
		}
	}
	return rows, ctx.Err()
}
