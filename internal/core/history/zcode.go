package history

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func validateZCodeWrite(w EventWrite) error {
	if w.RecordID == nil || w.SourceFile == "" || w.Precedence != NativeLog {
		return errors.New("ZCode 用量缺少原生来源或请求 ID")
	}
	e := model.UsageEvent{Agent: model.ZCode, SourcePath: w.SourceFile, RecordID: *w.RecordID}
	scheme, id, ok := e.NativeIdentity()
	if !ok || w.EventKey != e.NativeSourceKey() || len(w.Aliases) != 1 ||
		w.Aliases[0] != (EventAlias{App: model.ZCode, Scheme: scheme, Value: id}) {
		return errors.New("ZCode 请求身份与来源不一致")
	}
	if len(w.Origins) != 1 || w.Origins[0].Kind != "native_file" || w.Origins[0].Key != w.EventKey {
		return errors.New("ZCode 来源证据与账本行不一致")
	}
	if w.Tokens.Input == 0 && w.Tokens.Output == 0 && w.Tokens.CacheRead == 0 && w.Tokens.CacheWrite == 0 {
		return errors.New("ZCode 全零用量记录")
	}
	return nil
}

func classifyZCodeRow(row Row, w EventWrite, old model.TokenCounts) WriteClass {
	if !sameText(row.RecordID, w.RecordID) || !sameText(row.SessionID, w.SessionID) {
		return Conflict
	}
	sameUsage := row.TsSeconds == w.TS.Unix() && row.TsNanos == int64(w.TS.Nanosecond()) &&
		row.ModelRaw == w.ModelRaw && old == w.Tokens
	if row.EventKey == w.EventKey {
		if !sameUsage || (row.ProjectKey == nil && w.ProjectKey != nil) {
			return Update
		}
		return Unchanged
	}
	if sameUsage {
		return Unchanged
	}
	return Conflict
}

// writeZCodeEvents processes the existing owner (or first preferred source)
// of each request before its mirrors, even when discovery order has changed
// since that owner was first recorded. A correction is one atomic replacement.
func writeZCodeEvents(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, gen uint64, summary *WriteSummary) (bool, error) {
	if len(writes) == 0 {
		return false, nil
	}
	owners := make(map[string]string)
	var mirrors []EventWrite
	var changed bool
	apply := func(w EventWrite) error {
		inserted, updated := summary.Inserted, summary.Updated
		_, err := writeEventsInTx(ctx, q, []EventWrite{w}, gen, false, summary)
		changed = changed || inserted != summary.Inserted || updated != summary.Updated
		return err
	}
	for _, w := range writes {
		request := *w.RecordID
		owner, known := owners[request]
		if !known {
			alias := w.Aliases[0]
			id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: alias.App.String(), Scheme: alias.Scheme, Value: alias.Value})
			switch {
			case errors.Is(err, sql.ErrNoRows):
				owner = w.EventKey
			case err != nil:
				return false, err
			default:
				row, err := q.GetEvent(ctx, id)
				if err != nil {
					return false, err
				}
				owner = row.EventKey
			}
			owners[request] = owner
		}
		if w.EventKey != owner {
			mirrors = append(mirrors, w)
			continue
		}
		if err := apply(w); err != nil {
			return false, err
		}
	}
	for _, w := range mirrors {
		if err := apply(w); err != nil {
			return false, err
		}
	}
	return changed, nil
}
