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

func proxyReimportCandidate(w EventWrite) bool {
	return w.Precedence == CcsImport && w.App == model.ClaudeCode && len(w.Aliases) != 0 &&
		strings.HasPrefix(w.EventKey, "ccs|claude|proxy|")
}

func conflictingDonor(session *string, donor string) bool {
	return nonempty(session) && *session != donor
}

// Only a complete donor alias from the same CCS proxy can reconcile a
// previously separate native row. The native terminal can exceed the proxy.
func reimportProxy(ctx context.Context, q *sqlcgen.Queries, w EventWrite, rows []Row) (claudeAliasUpgrade, error) {
	var none claudeAliasUpgrade
	// Ordinary writes also add aliases. Validate every donation before
	// deciding whether this import needs a legacy alias upgrade.
	var proxy Row
	if len(rows) > 0 {
		proxy = rows[0]
	}
	var donor, message string
	for _, a := range w.Aliases {
		if a.Scheme != "claude-message" || a.App != w.App {
			continue
		}
		var ok bool
		donor, message, ok = decodeClaudeMessage(a.Value)
		if !ok || conflictingDonor(w.SessionID, donor) {
			return none, errors.New("身份冲突：无法核实代理与捐赠消息的会话")
		}
		if nonempty(w.RecordID) && *w.RecordID != message {
			return none, errors.New("身份冲突：代理消息与捐赠消息不符")
		}
		if nonempty(proxy.RecordID) && *proxy.RecordID != message {
			return none, errors.New("身份冲突：原生消息与捐赠消息不符")
		}
		if !conflictingDonor(proxy.SessionID, donor) {
			continue
		}
		if proxy.OriginRank != int64(NativeLog) || !nonempty(proxy.RecordID) {
			return none, errors.New("身份冲突：旧代理的会话与捐赠消息的会话不符")
		}
		owner, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: proxy.App, Scheme: a.Scheme, Value: a.Value})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return none, err
		}
		if owner != proxy.ID {
			return none, errors.New("身份冲突：捐赠消息不属于已有原生副本")
		}
	}
	if proxy.EventKey != w.EventKey || proxy.OriginRank != int64(CcsImport) || nonempty(proxy.RecordID) {
		return none, nil
	}
	if len(rows) > 2 || len(w.Aliases) != 1 || donor == "" || strings.Contains(w.Aliases[0].Value, "|") ||
		len(w.Origins) != 1 || len(w.CodeBuddyObservations) != 0 ||
		w.Origins[0].Kind != "ccs_request" || w.Origins[0].Key != w.EventKey {
		return none, nil
	}
	a := w.Aliases[0]
	old := donor + "|" + message
	id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: a.Scheme, Value: old})
	if errors.Is(err, sql.ErrNoRows) {
		return none, nil
	}
	if err != nil || id != proxy.ID {
		return none, err
	}
	if !rowContentEqual(proxy, w) {
		return none, nil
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
	if native.OriginRank != int64(NativeLog) || !nonempty(native.SessionID) || !nonempty(native.RecordID) {
		return none, nil
	}
	if message != *native.RecordID {
		return none, nil
	}
	tokens, err := native.TokensParsed()
	if err != nil {
		return none, err
	}
	e := claudeUsage(time.Unix(native.TsSeconds, native.TsNanos), native.ModelRaw, native.SessionID, native.RecordID, tokens)
	if ok, err := verifyReimportMember(ctx, q, native, e, donor); err != nil || !ok {
		return none, err
	}
	u.proxyID, u.alias.EventID = id, native.ID
	return u, nil
}

// Import preserves the native payload. A shared row needs membership
// evidence, not a new choice of representative or project.
func verifyReimportMember(ctx context.Context, q *sqlcgen.Queries, row Row, e model.UsageEvent, donor string) (bool, error) {
	links, err := q.CountClaudeLinks(ctx, row.ID)
	if err != nil {
		return false, err
	}
	if links.Messages == 1 {
		if donor != e.SessionID {
			return false, nil
		}
		_, winner, err := readClaudeWinner(ctx, q, row, e, EventWrite{})
		return winner != "", err
	}
	proofs, err := q.ListClaudeCopyAliases(ctx, row.ID)
	if err != nil || len(proofs) != 1 || !matchesClaudeCopy(e, proofs[0]) {
		return false, err
	}
	// readHits matched the donor alias. Verify the representative alias
	// too, then reproduce each member's terminal from its owned origins.
	owner, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: row.App, Scheme: "claude-message", Value: model.IdentityPair(e.SessionID, e.RecordID)})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || owner != row.ID {
		return false, err
	}
	winner, err := q.GetMeta(ctx, claudeWinnerKey(row.ID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	saved := err == nil
	member := e
	member.SessionID = donor
	var representative, matched bool
	err = visitNativeOrigins(ctx, q, row.ID, e.Agent, func(key string) bool {
		if !saved || key == winner {
			if _, ok := verifiedPosition(e, key); ok {
				representative = true
			}
		}
		if _, ok := verifiedPosition(member, key); ok {
			matched = true
		}
		return !representative || !matched
	})
	return representative && matched, err
}

func (h *DB) planProxyReimports(ctx context.Context, writes []EventWrite) (map[int]claudeAliasUpgrade, error) {
	var plan map[int]claudeAliasUpgrade
	var snap *ReadSnapshot
	for i, w := range writes {
		if !proxyReimportCandidate(w) {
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
