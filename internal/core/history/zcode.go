package history

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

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

// A v2 NULL can stand for either NULL or empty text. Record independent
// evidence for new SQL NULLs at insertion, never on replay of an old row.
func zcodeNullSessionKey(id int64) string { return "zcode_null_session:" + strconv.FormatInt(id, 10) }

func classifyNullableZCodeSession(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite) (storedWriteDecision, error) {
	decision := storedWriteDecision{class: Conflict, payload: w}
	owner, err := q.GetMeta(ctx, zcodeNullSessionKey(row.ID))
	if err == nil && owner == row.EventKey {
		decision.class, err = classifyRow(row, w, false)
		return decision, err
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return decision, err
	}
	// v2 obtained the project only through a successful join on a text
	// session id. SQL NULL could never join. Require the same project and
	// the entire unchanged observation from the original ledger.
	if errors.Is(err, sql.ErrNoRows) && w.SessionID != nil && *w.SessionID == "" && row.ProjectKey != nil &&
		row.EventKey == w.EventKey && row.OriginRank == int64(NativeLog) {
		row.SessionID = w.SessionID
		if rowContentEqual(row, w) {
			decision.class = Update
			return decision, nil
		}
	}
	decision.legacySession = true
	return decision, nil
}

func (d *DB) zcodeSessionRepairs(ctx context.Context, writes []EventWrite) (map[string]int64, error) {
	for _, w := range writes {
		if w.SessionID != nil && *w.SessionID == "" && w.ProjectKey != nil {
			snap, err := d.ReadSnapshot(ctx)
			if err != nil {
				return nil, err
			}
			approved, err := pendingZCodeSessionRepairs(ctx, snap.q, writes)
			return approved, errors.Join(err, snap.Close())
		}
	}
	return nil, nil
}

func pendingZCodeSessionRepairs(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite) (map[string]int64, error) {
	var approved map[string]int64
	for _, w := range writes {
		if w.SessionID == nil || *w.SessionID != "" || w.ProjectKey == nil {
			continue
		}
		id, err := q.FindEventByKey(ctx, w.EventKey)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		r, err := q.GetEvent(ctx, id)
		if err != nil {
			return nil, err
		}
		if r.SessionID != nil {
			continue
		}
		decision, err := classifyNullableZCodeSession(ctx, q, Row(r), w)
		if err != nil {
			return nil, err
		}
		if decision.class == Update {
			if approved == nil {
				approved = make(map[string]int64)
			}
			approved[w.EventKey] = id
		}
	}
	return approved, nil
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
func writeZCodeEvents(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, gen uint64, summary *WriteSummary, approved map[string]int64) (bool, error) {
	if len(writes) == 0 {
		return false, nil
	}
	owners := make(map[string]string)
	var mirrors []EventWrite
	var changed bool
	apply := func(w EventWrite) error {
		inserted, updated := summary.Inserted, summary.Updated
		allow := false
		if expected, ok := approved[w.EventKey]; ok {
			id, err := q.FindEventByKey(ctx, w.EventKey)
			if err != nil {
				return err
			}
			allow = id == expected
		}
		_, err := writeEventsInTx(ctx, q, []EventWrite{w}, gen, allow, summary)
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
