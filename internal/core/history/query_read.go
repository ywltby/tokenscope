package history

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// HasStoredUsage checks both grains without counting or decoding rows.
func (s *ReadSnapshot) HasStoredUsage(ctx context.Context) (bool, error) {
	found, err := s.q.HasStoredUsage(ctx)
	return found != nil && *found, err
}

// EventCountOf counts stored facts, including those excluded from report visibility.
func (d *DB) EventCountOf(ctx context.Context, app model.AgentKind) (uint64, error) {
	count, err := sqlcgen.New(d.reader).CountEventsForApp(ctx, app.String())
	return uint64(count), err
}

// StorageCounts reads the file and event counters at the same commit, even
// if a collector or a CCS import is writing concurrently.
func (s *ReadSnapshot) StorageCounts(ctx context.Context, apps []model.AgentKind) (files, events uint64, err error) {
	n, err := s.q.CountSourceFiles(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, app := range apps {
		count, err := s.q.CountEventsForApp(ctx, app.String())
		if err != nil {
			return 0, 0, err
		}
		events, err = model.CheckedAddU64(events, uint64(count))
		if err != nil {
			return 0, 0, err
		}
	}
	return uint64(n), events, nil
}

// DailyRollups returns rollups from the same frozen snapshot as query rows.
func (s *ReadSnapshot) DailyRollups(ctx context.Context, app *model.AgentKind) ([]StoredRollup, error) {
	if app != nil && *app != model.ClaudeCode {
		return []StoredRollup{}, nil
	}
	return listStatsRollups(ctx, s.q)
}

// QueryRow is the small retained index for one visible query event.
type QueryRow struct {
	ID       int64
	TS       time.Time
	RecordID string
}

const queryReadBatch = 256

// StreamQueryRows reads just the row key, timestamp and sort tie-breaker.
func (s *ReadSnapshot) StreamQueryRows(ctx context.Context, window RowWindow, visit func(QueryRow) error) error {
	start, end := int64(math.MinInt64), int64(math.MaxInt64)
	startNano, endNano := int64(0), int64(1_000_000_000)
	if window.Start != nil {
		start, startNano = window.Start.Unix(), int64(window.Start.Nanosecond())
	}
	if window.End != nil {
		end, endNano = window.End.Unix(), int64(window.End.Nanosecond())
	}
	if end < start || (end == start && endNano <= startNano) {
		return nil
	}
	p := sqlcgen.ScanQueryRowIndexParams{
		AppFilter: queryAppFilter(window.App), WindowStart: start, WindowEnd: end,
		AfterSecond: start, AfterNanos: startNano - 1, AfterID: math.MaxInt64, BatchSize: queryReadBatch,
	}
	for {
		// Seek to the cursor second without skipping rows tied at that second.
		p.WindowStart = max(start, p.AfterSecond)
		rows, err := s.q.ScanQueryRowIndex(ctx, p)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.TsSeconds == end && row.TsNanos >= endNano {
				return nil
			}
			if err = visit(QueryRow{ID: row.ID, TS: time.Unix(row.TsSeconds, row.TsNanos).UTC(),
				RecordID: queryText(row.RecordID, "")}); err != nil {
				return err
			}
			p.AfterSecond, p.AfterNanos, p.AfterID = row.TsSeconds, row.TsNanos, row.ID
		}
		if len(rows) < queryReadBatch {
			return nil
		}
	}
}

// QueryEvent projects a history fact into a query-facing usage event.
type QueryEvent struct {
	ID    int64
	Event model.UsageEvent
}

// StreamDashboard reads the index and pricing inputs together for an
// unbounded summary. Equal instants are ordered by the query layer.
func (s *ReadSnapshot) StreamDashboard(ctx context.Context, app *model.AgentKind, visit func([]QueryEvent) error) error {
	p := sqlcgen.ScanDashboardParams{AppFilter: queryAppFilter(app),
		BeforeSecond: math.MaxInt64, BeforeNanos: 1_000_000_000, BeforeID: math.MaxInt64}
	for {
		rows, err := s.q.ScanDashboard(ctx, p)
		if err != nil {
			return err
		}
		batch := make([]QueryEvent, len(rows))
		for i, r := range rows {
			item, err := queryEventBase(r.ID, r.App, r.TsSeconds, r.TsNanos, r.ModelRaw, r.ProjectKey,
				r.InputTokens, r.OutputTokens, r.CacheWriteTokens, r.CacheReadTokens, r.CacheWrite5m, r.CacheWrite1h)
			if err != nil {
				return err
			}
			item.Event.ModelMissing = r.ModelMissing != 0
			item.Event.RecordID = queryText(r.RecordID, "")
			batch[i] = item
		}
		if len(batch) > 0 {
			if err := visit(batch); err != nil {
				return err
			}
		}
		if len(rows) < queryReadBatch {
			return ctx.Err()
		}
		last := rows[len(rows)-1]
		p.BeforeSecond, p.BeforeNanos, p.BeforeID = last.TsSeconds, last.TsNanos, last.ID
	}
}

func (s *ReadSnapshot) FetchQueryEvents(ctx context.Context, ids []int64) ([]QueryEvent, error) {
	return fetchQueryEvents(ctx, ids, s.q.FetchQueryEvents, func(r *sqlcgen.UsageEvent) int64 { return r.ID }, func(r sqlcgen.UsageEvent) (QueryEvent, error) {
		item, err := queryEventBase(r.ID, r.App, r.TsSeconds, r.TsNanos, r.ModelRaw, r.ProjectKey,
			r.InputTokens, r.OutputTokens, r.CacheWriteTokens, r.CacheReadTokens, r.CacheWrite5m, r.CacheWrite1h)
		if err != nil {
			return QueryEvent{}, err
		}
		item.Event.ModelMissing = r.ModelMissing != 0
		item.Event.CWDEvidence = r.CwdEvidence
		item.Event.RecordID = queryText(r.RecordID, "")
		item.Event.SessionID = queryText(r.SessionID, "")
		item.Event.ZCodeSessionPresent = item.Event.Agent == model.ZCode && r.SessionID != nil
		item.Event.SessionInitialCWD, item.Event.EventCWD = r.SessionInitialCwd, r.EventCwd
		return item, nil
	})
}

func (s *ReadSnapshot) FetchQuerySummary(ctx context.Context, ids []int64) ([]QueryEvent, error) {
	return fetchQueryEvents(ctx, ids, s.q.FetchQuerySummary, func(r *sqlcgen.FetchQuerySummaryRow) int64 { return r.ID }, func(r sqlcgen.FetchQuerySummaryRow) (QueryEvent, error) {
		item, err := queryEventBase(r.ID, r.App, r.TsSeconds, r.TsNanos, r.ModelRaw, r.ProjectKey,
			r.InputTokens, r.OutputTokens, r.CacheWriteTokens, r.CacheReadTokens, r.CacheWrite5m, r.CacheWrite1h)
		item.Event.ModelMissing = r.ModelMissing != 0
		return item, err
	})
}

func fetchQueryEvents[R any](ctx context.Context, ids []int64, fetch func(context.Context, []int64) ([]R, error),
	rowID func(*R) int64, project func(R) (QueryEvent, error)) ([]QueryEvent, error) {
	out := make([]QueryEvent, 0, len(ids))
	for len(ids) != 0 {
		n := min(queryReadBatch, len(ids))
		chunk := ids[:n]
		rows, err := fetch(ctx, chunk)
		if err != nil {
			return nil, err
		}
		// SQLite commonly returns row IDs in the reverse of the dashboard's
		// order. Build a small offset map only when that assumption fails.
		var offsets map[int64]int
		for i, id := range chunk {
			pos := len(rows) - 1 - i
			if pos < 0 || rowID(&rows[pos]) != id {
				if offsets == nil {
					offsets = make(map[int64]int, len(rows))
					for j := range rows {
						offsets[rowID(&rows[j])] = j
					}
				}
				var ok bool
				if pos, ok = offsets[id]; !ok {
					return nil, fmt.Errorf("frozen history row %d is missing", id)
				}
			}
			item, err := project(rows[pos])
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		ids = ids[n:]
	}
	return out, nil
}

func queryEventBase(id int64, agent string, seconds, nanos int64, raw string, project *string,
	input, output, write, read string, short, long *string) (QueryEvent, error) {
	app, err := model.ParseAgentKind(agent)
	if err != nil {
		return QueryEvent{}, err
	}
	t, err := parseRowTokens(input, output, write, read, short, long)
	if err != nil {
		return QueryEvent{}, err
	}
	return QueryEvent{ID: id, Event: model.UsageEvent{
		TS: time.Unix(seconds, nanos).UTC(), Agent: app, Model: raw, Project: queryText(project, model.UnknownProject),
		InputTokens: t.Input, OutputTokens: t.Output, CacheWriteTokens: t.CacheWrite, CacheReadTokens: t.CacheRead,
		CacheWrite5m: t.CacheWrite5m, CacheWrite1h: t.CacheWrite1h, CacheWriteSplitKnown: t.CacheWriteSplitKnown,
	}}, nil
}

func (s *ReadSnapshot) DistinctQueryModelIdentities(ctx context.Context, app *model.AgentKind) ([]string, error) {
	out := []string{}
	err := s.ForEachQueryModelIdentity(ctx, app, func(identity string) {
		out = append(out, identity)
	})
	return out, err
}

// ForEachQueryModelIdentity pages the ordered distinct dimension keys rather
// than materializing all event facts for old preference or coverage lookup.
func (s *ReadSnapshot) ForEachQueryModelIdentity(ctx context.Context, app *model.AgentKind, visit func(string)) error {
	p := sqlcgen.DistinctQueryModelIdentitiesParams{AppFilter: queryAppFilter(app)}
	for {
		models, err := s.q.DistinctQueryModelIdentities(ctx, p)
		if err != nil {
			return err
		}
		for _, identity := range models {
			visit(identity)
		}
		if len(models) < queryReadBatch {
			return nil
		}
		p.ModelAfter = &models[len(models)-1]
	}
}

func queryAppFilter(app *model.AgentKind) *string {
	if app == nil {
		return nil
	}
	text := app.String()
	return &text
}

func queryText(text *string, fallback string) string {
	if text == nil {
		return fallback
	}
	return *text
}
