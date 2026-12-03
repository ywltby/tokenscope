package history

import (
	"context"
	"math"
	"slices"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// ScanCoverageEvents reads the visible events for the selected stored model
// identities in this snapshot. SQL chunks bound both the number of keys and the
// event projection. Ordering across distinct chunks is not significant to the
// coverage counters.
func (s *ReadSnapshot) ScanCoverageEvents(ctx context.Context, app *model.AgentKind, storedModels []string, visit func(model.UsageEvent) error) error {
	keys := slices.Clone(storedModels)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	const modelBatch = 256
	for chunk := range slices.Chunk(keys, modelBatch) {
		p := sqlcgen.ScanCoverageEventsParams{AppFilter: queryAppFilter(app), ModelIdentities: chunk,
			AfterSecond: math.MinInt64, AfterNanos: -1, AfterID: math.MinInt64}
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
	}
	return nil
}
