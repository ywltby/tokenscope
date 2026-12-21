package history

import (
	"context"
	"math"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// CoverageIdentities reads a superset from the covering model index. The
// actual event projection below still enforces app and visibility predicates.
func (s *ReadSnapshot) CoverageIdentities(ctx context.Context, visit func(string) error) error {
	var after *string
	for {
		keys, err := s.q.CoverageIdentities(ctx, after)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if err := visit(key); err != nil {
				return err
			}
		}
		if len(keys) < queryReadBatch {
			return nil
		}
		after = &keys[len(keys)-1]
	}
}

// ScanCoverageEvents uses one identity at a time so idx_usage_model_time
// satisfies both the cursor and ORDER BY without sorting every remaining
// match again on each page. The time window is half-open in UTC seconds.
func (s *ReadSnapshot) ScanCoverageEvents(ctx context.Context, app *model.AgentKind, identity string, start, end int64, visit func(model.UsageEvent) error) error {
	p := sqlcgen.ScanCoverageEventsParams{AppFilter: queryAppFilter(app), ModelIdentity: identity,
		AfterSecond: start, AfterNanos: -1, AfterID: math.MinInt64, EndSecond: end}
	for {
		rows, err := s.q.ScanCoverageEvents(ctx, p)
		if err != nil {
			return err
		}
		for _, r := range rows {
			event, err := queryEventBase(r.ID, r.App, r.TsSeconds, r.TsNanos, r.ModelRaw, nil,
				r.InputTokens, r.OutputTokens, r.CacheWriteTokens, r.CacheReadTokens, r.CacheWrite5m, r.CacheWrite1h)
			if err != nil {
				return err
			}
			if err := visit(event.Event); err != nil {
				return err
			}
		}
		if len(rows) < queryReadBatch {
			break
		}
		last := rows[len(rows)-1]
		p.AfterSecond, p.AfterNanos, p.AfterID = last.TsSeconds, last.TsNanos, last.ID
	}
	return nil
}
