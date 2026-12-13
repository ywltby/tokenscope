package history

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func pendingProxyKey(id int64) string {
	return "claude_pending_proxy:" + strconv.FormatInt(id, 10)
}

func (s *ReadSnapshot) PendingClaudeProxies(ctx context.Context) (uint64, error) {
	n, err := s.q.CountPendingClaudeProxies(ctx)
	return uint64(n), err
}

// The warning belongs to the unresolved alias, not the last file scan.
func markPendingProxy(ctx context.Context, q *sqlcgen.Queries, u claudeAliasUpgrade) (bool, error) {
	a := u.alias
	lookup := func(value string) (int64, error) {
		return q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: model.ClaudeCode.String(), Scheme: "claude-message", Value: value})
	}
	id, err := lookup(a.OldValue)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || id != a.EventID {
		return false, err
	}
	native, err := lookup(a.NewValue)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || native == id {
		return false, err
	}
	key := pendingProxyKey(id)
	prev, err := q.GetMeta(ctx, key)
	if err == nil && prev == a.OldValue {
		return false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return true, q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: key, Value: a.OldValue})
}

// Only a complete donor alias from the same CCS proxy can reconcile a
// previously separate native row. The native terminal can exceed the proxy.
func reimportProxy(ctx context.Context, q *sqlcgen.Queries, w EventWrite, rows []Row) (claudeAliasUpgrade, error) {
	var none claudeAliasUpgrade
	if w.Precedence != CcsImport || w.App != model.ClaudeCode || len(rows) == 0 || len(rows) > 2 ||
		!strings.HasPrefix(w.EventKey, "ccs|claude|proxy|") || len(w.Aliases) != 1 || len(w.Origins) != 1 ||
		w.Aliases[0].Scheme != "claude-message" || w.Aliases[0].App != w.App || len(w.CodeBuddyObservations) != 0 ||
		w.Origins[0].Kind != "ccs_request" || w.Origins[0].Key != w.EventKey {
		return none, nil
	}
	proxy := rows[0]
	if proxy.EventKey != w.EventKey || proxy.OriginRank != int64(CcsImport) || nonempty(proxy.SessionID) || nonempty(proxy.RecordID) ||
		!rowContentEqual(proxy, w) {
		return none, nil
	}
	a := w.Aliases[0]
	old, ok := legacyClaudeSpelling(a.Value)
	if !ok {
		return none, nil
	}
	id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: a.Scheme, Value: old})
	if errors.Is(err, sql.ErrNoRows) {
		return none, nil
	}
	if err != nil || id != proxy.ID {
		return none, err
	}
	links, err := q.CountClaudeLinks(ctx, id)
	if err != nil || links.Aliases != 1 || links.Origins != 1 {
		return none, err
	}
	if ok, err := legacyProxyHit(ctx, q, proxy, w); err != nil || !ok {
		return none, err
	}
	u := claudeAliasUpgrade{alias: sqlcgen.UpgradeClaudeMessageAliasParams{EventID: id, OldValue: old, NewValue: a.Value}}
	if len(rows) == 1 {
		// A different donor split resolves the warning even when the
		// original file is temporarily empty. Leave the native row alone.
		return u, nil
	}
	native := rows[1]
	if native.OriginRank != int64(NativeLog) || !nonempty(native.SessionID) || !nonempty(native.RecordID) ||
		a.Value != model.IdentityPair(*native.SessionID, *native.RecordID) {
		return none, nil
	}
	tokens, err := native.TokensParsed()
	if err != nil {
		return none, err
	}
	e := claudeUsage(time.Unix(native.TsSeconds, native.TsNanos), native.ModelRaw, native.SessionID, native.RecordID, tokens)
	_, winner, err := readClaudeWinner(ctx, q, native, e, EventWrite{})
	if err != nil || winner == "" {
		return none, err
	}
	u.proxyID, u.alias.EventID = id, native.ID
	return u, nil
}

func (h *DB) planProxyReimports(ctx context.Context, writes []EventWrite) (map[int]claudeAliasUpgrade, error) {
	var plan map[int]claudeAliasUpgrade
	var snap *ReadSnapshot
	for i, w := range writes {
		if w.App != model.ClaudeCode || len(w.Aliases) != 1 || !strings.HasPrefix(w.Aliases[0].Value, "v2:") || !strings.HasPrefix(w.EventKey, "ccs|claude|proxy|") {
			continue
		}
		if snap == nil {
			var err error
			snap, err = h.ReadSnapshot(ctx)
			if err != nil {
				return nil, err
			}
			defer snap.Close()
		}
		rows, _, err := readHits(ctx, snap.q, w)
		if err != nil {
			return nil, err
		}
		u, err := reimportProxy(ctx, snap.q, w, rows)
		if err != nil {
			return nil, err
		}
		if u.alias.EventID != 0 {
			if plan == nil {
				plan = make(map[int]claudeAliasUpgrade)
			}
			plan[i] = u
		}
	}
	return plan, nil
}
