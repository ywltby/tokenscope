package history

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// A separate CCS receipt is evidence for just one donor, never for all
// aliases previously assigned to this proxy. Require both the exact source
// key and the independently verified message on that same event.
func (c *ClaudeProxyClaims) findSessionOrigins(ctx context.Context, q *sqlcgen.Queries, donors []EventWrite) error {
	seen := make(map[string]bool)
	for i := range donors {
		d := &donors[i]
		if len(d.Aliases) != 1 || !validCCSSession(d, d.Aliases[0]) {
			continue
		}
		value := d.Aliases[0].Value
		if _, found := slices.BinarySearch(c.values, value); !found {
			continue
		}
		id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "ccs_request", OriginKey: d.EventKey})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if id != c.id {
			continue
		}
		if ok, err := legacyProxyMatches(c.raw(), *d); err != nil {
			return err
		} else if !ok || seen[d.EventKey] || c.sessionKeys[value] != "" {
			return errors.New("身份冲突：旧代理的会话来源无法逐条核实")
		}
		if c.sessionKeys == nil {
			c.sessionKeys = make(map[string]string)
		}
		c.sessionKeys[value], seen[d.EventKey] = d.EventKey, true
	}
	return nil
}

func (c *ClaudeProxyClaims) transferSession(ctx context.Context, q *sqlcgen.Queries, w EventWrite) error {
	a := w.Aliases[0] // reassign checked the single outgoing alias
	key := c.sessionKeys[a.Value]
	if key == "" {
		return nil
	}
	if w.CCSSession == nil || w.CCSSession.EventKey != key {
		return errNeedsCorrectionBackup
	}
	to, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value})
	if err != nil {
		return err
	}
	if to == c.id {
		return errNeedsCorrectionBackup
	}
	// Single owners have been released as a group. A multi-message
	// proxy keeps its other sessions, so only replace a departing key.
	if c.Multiple() && c.reanchor {
		row, err := q.GetEvent(ctx, c.id)
		if err != nil {
			return err
		}
		if row.EventKey == key {
			row.EventKey = c.proxy.EventKey
			if err := updateEventRow(ctx, q, Row(row)); err != nil {
				return err
			}
		}
	}
	return q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{
		Kind: "ccs_request", OriginKey: key, PreviousOwner: c.id, Keeper: to,
	})
}

// A proxy can declare its own session:<message> ID. Verify it before
// applying the shared time, usage, session and model checks. Keep legacy
// alias recovery stricter: it requires an anonymous message field.
func sessionProxyMatches(proxy Row, donor EventWrite) (bool, error) {
	if nonempty(proxy.RecordID) {
		if !sameText(proxy.RecordID, donor.RecordID) || proxy.EventKey != "ccs|claude|proxy|session:"+*proxy.RecordID {
			return false, nil
		}
		proxy.RecordID = nil
	}
	return legacyProxyMatches(proxy, donor)
}

func storedSessionProxy(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite) (bool, error) {
	owner, err := q.ClaudeMessageProxy(ctx, w.Aliases[0].Value)
	if errors.Is(err, sql.ErrNoRows) {
		// The read-only preview still sees the original spelling. The
		// transaction upgrades it before writing this session's receipt.
		if _, old, encoded := legacyPair(w); encoded && sameText(row.SessionID, w.SessionID) {
			owner, err = q.ClaudeMessageProxy(ctx, old)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	if row.EventKey != w.EventKey && row.EventKey != owner.OriginKey {
		// A previously imported sibling can still own the primary key.
		// Check its receipt and its own message on this exact event.
		if ok, err := ownsSessionKey(ctx, q, row, *w.SessionID); err != nil || !ok {
			return false, err
		}
	}
	row.EventKey = owner.OriginKey
	if nonempty(row.RecordID) {
		// A declared alias alone does not prove a successful response.
		digest, err := q.GetMeta(ctx, proxyProofKey(row.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil || digest != proxyDigest(row) {
			return false, err
		}
	}
	if ok, err := sessionProxyMatches(row, w); err != nil || !ok {
		return false, err
	}
	return ownsCCSOrigin(ctx, q, row)
}

func ownsSessionKey(ctx context.Context, q *sqlcgen.Queries, row Row, session string) (bool, error) {
	rest, ok := strings.CutPrefix(row.EventKey, "ccs|claude|")
	source, message, split := strings.Cut(rest, "|session:")
	if !ok || !split || message == "" || !CCSSessionSource(source) {
		return false, nil
	}
	id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{
		App: row.App, Scheme: "claude-message", Value: model.IdentityPair(session, message),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || id != row.ID {
		return false, err
	}
	return ownsCCSOrigin(ctx, q, row)
}

// CC Switch may replace session:<id> with a successful proxy between
// snapshots. Only a sole matching session receipt can stand in for the
// missing session row. A native terminal must have its own winner proof.
func matchesDeclaredSession(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite, previous *Row) (bool, error) {
	if !sameText(row.SessionID, w.SessionID) || !sameText(row.RecordID, w.RecordID) ||
		row.EventKey != "ccs|claude|session_log|session:"+*w.RecordID {
		return false, nil
	}
	receipts, err := q.ClaudeCCSReceipts(ctx, row.ID)
	if err != nil || len(receipts) != 1 || receipts[0].OriginKey != row.EventKey || !sameText(receipts[0].SourceModelRaw, &row.ModelRaw) {
		return false, err
	}
	tokens, err := row.TokensParsed()
	if err != nil {
		return false, err
	}
	ts := time.Unix(row.TsSeconds, row.TsNanos)
	if row.OriginRank == int64(NativeLog) {
		e := claudeUsage(ts, row.ModelRaw, row.SessionID, row.RecordID, tokens)
		return verifyReimportMember(ctx, q, row, e, *w.SessionID, nil)
	}
	links, err := q.CountClaudeLinks(ctx, row.ID)
	if err != nil || links.Origins != 1 || links.Messages != 1 || links.Aliases != 1 || row.OriginRank != int64(CcsImport) || row.TsNanos != 0 {
		return false, err
	}
	donor := EventWrite{TS: ts, ModelRaw: row.ModelRaw, SessionID: row.SessionID, RecordID: row.RecordID, Tokens: tokens}
	if previous != nil {
		if ok, err := legacyProxyMatches(*previous, donor); err != nil || !ok {
			return false, err
		}
	}
	return sessionProxyMatches(simulateImportRow(row.ID, w.EventKey, w), donor)
}

// A successful proxy and a filtered session are different representations
// of one request. The session may omit cache creation even if it is newer.
// Keep the original event key, whichever representation arrived first.
func classifyImportRow(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite, byCopy bool) (WriteClass, error) {
	if w.App == model.ClaudeCode && w.Precedence == CcsImport && row.OriginRank == int64(CcsImport) && len(w.Aliases) == 1 {
		a := w.Aliases[0]
		switch {
		case proxyReimportCandidate(w) && w.successfulProxy() && validCCSSession(w.CCSSession, a) &&
			rowContentEqual(row, *w.CCSSession) && !rowContentEqual(row, w) &&
			(row.EventKey == w.CCSSession.EventKey || row.EventKey == w.EventKey):
			// This also repairs a proxy payload replaced by a session on an older import.
			if owned, err := ownsCCSOrigin(ctx, q, row); err != nil {
				return "", err
			} else if owned {
				if ok, err := sessionProxyMatches(simulateImportRow(row.ID, w.EventKey, w), *w.CCSSession); err != nil || ok {
					return Update, err
				}
			}
		case declaredMessage(w) && !rowContentEqual(row, w):
			if ok, err := matchesDeclaredSession(ctx, q, row, w, nil); err != nil || ok {
				return Update, err
			}
		case validCCSSession(&w, a) && !rowContentEqual(row, w):
			if ok, err := storedSessionProxy(ctx, q, row, w); err != nil || ok {
				return Stale, err
			}
		}
	}
	return classifyRow(row, w, byCopy)
}

// A session-only replay may be the first input after a spelling upgrade.
// A stored session fixes the split in the old wire. Never guess it for an
// anonymous proxy or take a message from a group on a partial snapshot.
func priorSessionProxy(ctx context.Context, q *sqlcgen.Queries, w EventWrite) (Row, bool, error) {
	a, old, ok := legacyPair(w)
	if !ok || !validCCSSession(&w, a) {
		return Row{}, false, nil
	}
	id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: old})
	if errors.Is(err, sql.ErrNoRows) {
		return Row{}, false, nil
	}
	if err != nil {
		return Row{}, false, err
	}
	r, err := q.GetEvent(ctx, id)
	if err != nil || !sameText(r.SessionID, w.SessionID) {
		return Row{}, false, err
	}
	if ok, err := legacyProxyHit(ctx, q, Row(r), w); err != nil || !ok {
		return Row{}, false, err
	}
	links, err := q.CountClaudeLinks(ctx, id)
	return Row(r), links.Origins == 1 && links.Aliases == 1 && links.Messages == 1, err
}

// Only an independently stored session with both matching IDs and its own
// CCS key may supply an old spelling. Never rely on concatenation alone.
func oldSessionHit(ctx context.Context, q *sqlcgen.Queries, w EventWrite) (Row, bool, error) {
	if !proxyReimportCandidate(w) || !w.successfulProxy() || len(w.Aliases) != 1 ||
		strings.Contains(w.Aliases[0].Value, "|") || !validCCSSession(w.CCSSession, w.Aliases[0]) {
		return Row{}, false, nil
	}
	d := *w.CCSSession
	r, hit, err := legacyPairHit(ctx, q, d)
	if err != nil || !hit || r.EventKey != d.EventKey {
		return Row{}, false, err
	}
	owned, err := ownsCCSOrigin(ctx, q, r)
	if err != nil {
		return Row{}, false, err
	}
	links, err := q.CountClaudeLinks(ctx, r.ID)
	if err != nil {
		return Row{}, false, err
	}
	if !owned || !r.MatchesCCSSource(d) || links.Origins != 1 || links.Messages != 1 || links.Aliases != 1 {
		return Row{}, false, errors.New("身份冲突：无法核实旧会话的用量和来源")
	}
	return r, true, nil
}

func (moves proxyMoves) upgradeOldSession(ctx context.Context, q *sqlcgen.Queries, w EventWrite, rows []Row) (claudeAliasUpgrade, error) {
	var none claudeAliasUpgrade
	session, ok, err := oldSessionHit(ctx, q, w)
	if err != nil || !ok {
		return none, err
	}
	d := *w.CCSSession
	a, old, _ := legacyPair(d)
	conflict := errors.New("身份冲突：无法核实旧会话与成功代理的归属")
	if len(rows) == 0 || len(rows) > 2 || rows[len(rows)-1].ID != session.ID {
		return none, conflict
	}
	if match, err := sessionProxyMatches(simulateImportRow(0, w.EventKey, w), d); err != nil {
		return none, err
	} else if !match {
		return none, conflict
	}
	u := claudeAliasUpgrade{alias: sqlcgen.UpgradeClaudeMessageAliasParams{EventID: session.ID, OldValue: old, NewValue: a.Value}}
	if len(rows) == 1 {
		return u, nil
	}
	// A previous import may already have created the proxy with its
	// canonical alias. Keep a verified native terminal on that row.
	proxy := rows[0]
	if proxy.EventKey != w.EventKey {
		return none, conflict
	}
	owned, err := ownsCCSOrigin(ctx, q, proxy)
	if err != nil {
		return none, err
	}
	if !owned {
		return none, conflict
	}
	messages, err := q.ListClaudeProxyMessages(ctx, proxy.ID)
	if err != nil {
		return none, err
	}
	if moves.vacates(w, proxy.ID) {
		messages = nil
	}
	if len(messages) > 1 || len(messages) == 1 && messages[0] != a.Value {
		return none, conflict
	}
	if proxy.OriginRank == int64(NativeLog) {
		if len(messages) != 1 || !sameText(proxy.SessionID, d.SessionID) || !sameText(proxy.RecordID, d.RecordID) {
			return none, conflict
		}
	} else if !proxy.MatchesCCSSource(w) {
		return none, conflict
	}
	u.alias.EventID, u.mergeFrom = proxy.ID, session.ID
	return u, nil
}
