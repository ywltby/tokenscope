package history

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func subtractUsage(total, known model.TokenCounts) (model.TokenCounts, bool) {
	if total.Input < known.Input || total.Output < known.Output || total.CacheWrite < known.CacheWrite || total.CacheRead < known.CacheRead {
		return model.TokenCounts{}, false
	}
	return model.TokenCounts{Input: total.Input - known.Input, Output: total.Output - known.Output, CacheWrite: total.CacheWrite - known.CacheWrite, CacheRead: total.CacheRead - known.CacheRead}, true
}

// Reconcile all copies in this collection before trusting a counter. Keep
// the last accepted values as a floor even while their use is suspended.
func writeOpenCodeTotals(ctx context.Context, q *sqlcgen.Queries, files []SourceFileRecord, summary *WriteSummary) error {
	type candidate struct {
		model.OpenCodeCounter
		path     string
		conflict bool
	}
	byID := map[string]candidate{}
	for _, file := range files {
		if file.Key.App != model.OpenCode {
			continue
		}
		for _, c := range file.OpenCodeCounters {
			if !nonempty(&c.SessionID) {
				return errors.New("OpenCode 会话计数器缺少身份")
			}
			c.Blocked = c.Blocked || file.Fingerprint == "" || summary.openCodeBlocked[c.SessionID]
			if first, ok := byID[c.SessionID]; ok {
				if first.OpenCodeCounter != c || first.conflict {
					summary.openCodeConflict(file.Key.Path, c.SessionID)
					first.conflict = true
					byID[c.SessionID] = first
				}
				continue
			}
			byID[c.SessionID] = candidate{OpenCodeCounter: c, path: file.Key.Path}
		}
	}
	for sid, c := range byID {
		old, err := q.ReadOpenCodeTotal(ctx, sid)
		exists := err == nil
		if !exists && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var prior model.TokenCounts
		if exists {
			prior, err = parseRowTokens(old.InputTokens, old.OutputTokens, old.CacheWriteTokens, old.CacheReadTokens, nil, nil)
			if err != nil {
				return err
			}
			if !c.Blocked {
				_, monotonic := subtractUsage(c.Tokens, prior)
				if !monotonic || (old.SourceFile != "" && old.SourceFile != c.path && c.Tokens != prior) {
					c.conflict = true
				}
			}
		}
		if c.conflict {
			summary.openCodeConflict(c.path, sid)
			c.Blocked = true
		}
		if c.Blocked {
			if !exists {
				continue
			}
			c.Tokens, c.path = prior, old.SourceFile
		}
		if exists && c.Tokens == prior && c.Blocked == (old.Blocked != 0) && old.SourceFile == c.path {
			continue
		}
		put := sqlcgen.PutOpenCodeTotalParams{SessionID: sid, SourceFile: c.path,
			InputTokens: strconv.FormatUint(c.Tokens.Input, 10), OutputTokens: strconv.FormatUint(c.Tokens.Output, 10),
			CacheWriteTokens: strconv.FormatUint(c.Tokens.CacheWrite, 10), CacheReadTokens: strconv.FormatUint(c.Tokens.CacheRead, 10)}
		if c.Blocked {
			put.Blocked = 1
		}
		if err := q.PutOpenCodeTotal(ctx, put); err != nil {
			return err
		}
		summary.OpenCodeTotalsChanged = true
	}
	return nil
}

// OpenCodeBalance walks one session at a time on the same frozen transaction
// as the dashboard. Subtract before reducing so that no session can offset
// another's deficit. Never use SQLite SUM on decimal uint64 token strings.
func (s *ReadSnapshot) OpenCodeBalance(ctx context.Context) (model.BigTokenCounts, string, error) {
	var sum model.BigTokenCounts
	rows, err := s.tx.QueryContext(ctx, `SELECT t.session_id,t.source_file,
 t.input_tokens,t.output_tokens,t.cache_write_tokens,t.cache_read_tokens,
 coalesce(e.input_tokens,'0'),coalesce(e.output_tokens,'0'),coalesce(e.cache_write_tokens,'0'),coalesce(e.cache_read_tokens,'0')
 FROM opencode_session_totals t
 LEFT JOIN usage_events e ON e.app='opencode' AND e.session_id=t.session_id
 WHERE t.blocked=0 ORDER BY t.session_id`)
	if err != nil {
		return sum, "", err
	}
	defer rows.Close()
	var current, conflict string
	var remaining model.TokenCounts
	for rows.Next() {
		var id, path string
		var total, known model.TokenCounts
		if err := rows.Scan(&id, &path, &total.Input, &total.Output, &total.CacheWrite, &total.CacheRead,
			&known.Input, &known.Output, &known.CacheWrite, &known.CacheRead); err != nil {
			return sum, "", err
		}
		if current != id {
			sum = sum.AddCounts(remaining)
			current, remaining = id, total
		}
		var ok bool
		remaining, ok = subtractUsage(remaining, known)
		if !ok {
			conflict = path
		}
	}
	return sum.AddCounts(remaining), conflict, rows.Err()
}
