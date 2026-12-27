package history

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// A single writer transaction can insert, merge, correct and retract events.
// Capture what SQLite actually changed, not just the high-level counters.
// Publish only after commit. Skipped generations and other writers miss safely.
type appendBatch struct {
	generation uint64
	ids        []int64
	invalid    bool
}

func trackAppend(conn *sql.Conn) *appendBatch {
	b := new(appendBatch)
	err := conn.Raw(func(dc any) error {
		c, ok := dc.(driver.Conn)
		if !ok {
			b.invalid = true
			return nil
		}
		c.Raw().PreUpdateHook(func(m sqlite3.PreUpdateData) {
			if b.invalid || m.Table != "usage_events" {
				return
			}
			if m.Op != sqlite3.AUTH_INSERT || len(b.ids) >= 2048 {
				b.invalid = true
				return
			}
			b.ids = append(b.ids, m.NewRowID)
		})
		return nil
	})
	if err != nil {
		b.invalid = true
	}
	return b
}

func (b *appendBatch) stop(conn *sql.Conn) {
	_ = conn.Raw(func(dc any) error {
		if c, ok := dc.(driver.Conn); ok {
			c.Raw().PreUpdateHook(nil)
		}
		return nil
	})
}

// AddedRows proves that the original visible rows are still unchanged and
// returns the additional row keys. Never infer this from MAX(id) or time.
func (s *ReadSnapshot) AddedRows(ctx context.Context, previous *ReadSnapshot, from, to uint64, apps QueryApps) ([]QueryRow, bool, error) {
	if previous == nil || s.owner == nil || s.owner != previous.owner {
		return nil, false, nil
	}
	if from == to {
		return nil, true, nil
	}
	b := s.owner.lastAppend.Load()
	if b == nil || b.generation != to || from+1 != to {
		return nil, false, nil
	}
	out := make([]QueryRow, 0, len(b.ids))
	for ids := range slices.Chunk(b.ids, queryReadBatch) {
		rows, err := s.q.FetchQueryEvents(ctx, ids)
		if err != nil {
			return nil, false, err
		}
		if len(rows) != len(ids) {
			return nil, false, nil
		}
		for _, r := range rows {
			if !apps.Includes(model.AgentKind(r.App)) || (r.App != model.ClaudeCode.String() && r.OriginRank < 1) {
				continue
			}
			if isQoderApp(model.AgentKind(r.App)) {
				// An appended ledger must expand to request rows before merging.
				return nil, false, nil
			}
			out = append(out, QueryRow{ID: r.ID, TS: time.Unix(r.TsSeconds, r.TsNanos).UTC(), RecordID: queryText(r.RecordID, "")})
		}
	}
	return out, true, nil
}
