package history

import (
	"context"
	"database/sql"
	"errors"
	"slices"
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

func needsAliasReview(w EventWrite) bool {
	return proxyReimportCandidate(w) || len(w.Aliases) == 1 && !strings.Contains(w.Aliases[0].Value, "|") &&
		validCCSSession(&w, w.Aliases[0])
}

func conflictingDonor(session *string, donor string) bool {
	return nonempty(session) && *session != donor
}

// A native terminal may now represent a proxy, even under a different
// event key. Resolve the durable source before considering a new alias.
type ClaudeProxyBinding sqlcgen.ClaudeProxyBindingRow

func (b ClaudeProxyBinding) Conflicts(session, message string) bool {
	return conflictingDonor(b.SessionID, session) || nonempty(b.RecordID) && *b.RecordID != message
}

func (s *ReadSnapshot) ClaudeProxyBinding(ctx context.Context, key string) (ClaudeProxyBinding, error) {
	binding, err := s.q.ClaudeProxyBinding(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return ClaudeProxyBinding{}, nil
	}
	return ClaudeProxyBinding(binding), err
}

// ClaudeMessageProxy returns the verified source even when that proxy
// was purged from the current CCS snapshot. Never pin a bad legacy link.
func (s *ReadSnapshot) ClaudeMessageProxy(ctx context.Context, value string) (string, error) {
	return claudeMessageProxy(ctx, s.q, value)
}

func claudeMessageProxy(ctx context.Context, q *sqlcgen.Queries, value string) (string, error) {
	row, err := q.ClaudeMessageProxy(ctx, value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	binding := ClaudeProxyBinding{SessionID: row.SessionID, RecordID: row.RecordID}
	session, message, ok := decodeClaudeMessage(value)
	if !ok {
		return "", nil
	}
	if row.OriginRank == int64(CcsImport) && binding.Conflicts(session, message) {
		// An older session-only replay could replace the body, leaving
		// the primary session key and both message receipts intact.
		// Pin that key for allocation only. readProxyClaims must still
		// reproduce every donor before the stored payload can change.
		if conflictingDonor(row.SessionID, session) || !nonempty(row.RecordID) || strings.HasPrefix(row.OriginKey, "ccs|claude|proxy|session:") {
			return "", nil
		}
		id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "ccs_request", OriginKey: row.OriginKey})
		if err != nil {
			return "", err
		}
		r, err := q.GetEvent(ctx, id)
		if err != nil || !strings.HasSuffix(r.EventKey, "|session:"+message) {
			return "", err
		}
		if ok, err := ownsSessionKey(ctx, q, Row(r), session); err != nil || !ok {
			return "", err
		}
	}
	return row.OriginKey, nil
}

// A pre-v2 donor has no canonical alias yet. The concatenated spelling
// alone cannot identify it: prove the tuple against the proxy's own
// origin and the donor's CCS observation before reserving that proxy.
func (s *ReadSnapshot) LegacyClaudeMessageProxy(ctx context.Context, donor EventWrite) (Row, bool, error) {
	a, old, ok := legacyPair(donor)
	if !ok || a.App != model.ClaudeCode {
		return Row{}, false, nil
	}
	id, err := s.q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: old})
	if errors.Is(err, sql.ErrNoRows) {
		return Row{}, false, nil
	}
	if err != nil {
		return Row{}, false, err
	}
	row, err := s.q.GetEvent(ctx, id)
	if err != nil {
		return Row{}, false, err
	}
	if hit, err := legacyProxyMatches(Row(row), donor); err != nil || !hit {
		return Row{}, false, err
	}
	if err := verifyStandaloneProxy(ctx, s.q, Row(row)); err != nil {
		return Row{}, false, err
	}
	messages, err := s.q.ListClaudeProxyMessages(ctx, id)
	if err != nil {
		return Row{}, false, err
	}
	if slices.Contains(messages, a.Value) {
		// A partial upgrade on the same proxy already has a usable owner.
		return Row{}, false, nil
	}
	// Multiple aliases require a complete allocation proof from the matcher.
	return Row(row), len(messages) > 1, nil
}

// MatchesCCSSource checks the unmodified event at its original key.
func (r Row) MatchesCCSSource(w EventWrite) bool {
	return r.EventKey == w.EventKey && r.OriginRank == int64(CcsImport) && rowContentEqual(r, w)
}

// Preview and preflight project releases. In the transaction the releases
// are already visible, so always re-read the actual rows there.
func (moves proxyMoves) reviewImport(ctx context.Context, q *sqlcgen.Queries, w EventWrite, project bool) ([]Row, bool, claudeAliasUpgrade, error) {
	var u claudeAliasUpgrade
	rows, byCopy, err := readHits(ctx, q, w)
	if err != nil {
		return nil, false, u, err
	}
	if !proxyReimportCandidate(w) && len(rows) == 0 && needsAliasReview(w) {
		proxy, ok, err := priorSessionProxy(ctx, q, w)
		if err != nil || !ok {
			return nil, false, u, err
		}
		a, old, _ := legacyPair(w)
		u.alias = sqlcgen.UpgradeClaudeMessageAliasParams{EventID: proxy.ID, OldValue: old, NewValue: a.Value}
		return []Row{proxy}, false, u, nil
	}
	if project && len(moves) != 0 {
		for i, row := range rows {
			if outgoing, ok := moves[row.ID]; ok {
				rows[i] = outgoing.PreviousProxy.raw()
			}
		}
	}
	if project && w.ProxySplit != nil {
		rows, err = w.ProxySplit.project(w, rows)
	}
	if project && err == nil && w.declaration != nil {
		rows, err = w.declaration.project(w, rows)
	}
	if err == nil && proxyReimportCandidate(w) {
		u, err = moves.reimportProxy(ctx, q, w, rows)
	}
	return rows, byCopy, u, err
}

// A projected release keeps one raw CCS origin and no donated messages.
// Both spellings of an incoming session must see this same state.
func (moves proxyMoves) vacates(w EventWrite, id int64) bool {
	if d := w.declaration; d != nil && d.before.ID == id {
		return d.remaining.Messages == 0
	}
	return moves[id] != nil && !moves[id].PreviousProxy.Multiple() || w.ProxySplit != nil && w.EventKey == w.ProxySplit.second.EventKey && id == w.ProxySplit.released.ID
}

// Only a complete donor alias from the same CCS proxy can reconcile a
// previously separate native row. The native terminal can exceed the proxy.
func (moves proxyMoves) reimportProxy(ctx context.Context, q *sqlcgen.Queries, w EventWrite, rows []Row) (claudeAliasUpgrade, error) {
	var none claudeAliasUpgrade
	// Ordinary writes also add aliases. Validate every donation before
	// deciding whether this import needs a legacy alias upgrade.
	var proxy Row
	if len(rows) > 0 {
		proxy = rows[0]
	}
	// Direct batch callers may not have classified the input first. An
	// alias alone must never join two different proxy receipts.
	if proxy.ID != 0 && declaredMessage(w) {
		key, err := q.FindClaudeProxyOrigin(ctx, proxy.ID)
		if err == nil && key != w.EventKey {
			return none, errDeclaration
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return none, err
		}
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
	if w.PreviousProxy != nil {
		return w.PreviousProxy.reassign(ctx, q, w, rows, moves)
	}
	// An original proxy with no other hit has already included all
	// retained spellings in its declaration plan.
	if w.declaration != nil && len(rows) == 1 {
		return none, nil
	}
	if w.ProxySplit != nil && w.EventKey == w.ProxySplit.first.EventKey {
		return none, nil
	}
	if w.CCSSession != nil && len(rows) != 0 && rows[len(rows)-1].EventKey == w.CCSSession.EventKey {
		if u, err := moves.upgradeOldSession(ctx, q, w, rows); err != nil || u.alias.EventID != 0 {
			return u, err
		}
	}
	if proxy.EventKey != w.EventKey || proxy.OriginRank != int64(CcsImport) {
		return none, nil
	}
	// A proxy with a declared ID but no session can have been imported
	// without an alias. Only a complete, validated donor can join it.
	if nonempty(proxy.RecordID) && (len(rows) != 2 || len(w.Aliases) != 1 ||
		!w.successfulProxy() || !validCCSSession(w.CCSSession, w.Aliases[0])) {
		return none, nil
	}
	// Several messages may still share one proxy until another arrives.
	// Upgrade its one verified old spelling now, before the new aliases
	// are added. All donors have already passed the conflict checks above.
	if len(rows) == 1 && len(w.Aliases) > 1 && w.CCSSession != nil {
		a, _, ok := legacyPair(*w.CCSSession)
		if !ok || !validCCSSession(w.CCSSession, a) || !slices.Contains(w.Aliases, a) {
			return none, nil
		}
		w.Aliases = w.CCSSession.Aliases
		donor, message = *w.CCSSession.SessionID, *w.CCSSession.RecordID
	}
	if len(rows) > 2 || len(w.Aliases) != 1 || donor == "" ||
		len(w.Origins) != 1 || len(w.CodeBuddyObservations) != 0 ||
		w.Origins[0].Kind != "ccs_request" || w.Origins[0].Key != w.EventKey || !rowContentEqual(proxy, w) {
		return none, nil
	}
	a := w.Aliases[0]
	if len(rows) == 1 && strings.Contains(a.Value, "|") {
		return none, nil
	}
	links, err := q.CountClaudeLinks(ctx, proxy.ID)
	if d := w.declaration; d != nil && d.before.ID == proxy.ID {
		links = d.remaining
	} else if moves.vacates(w, proxy.ID) {
		links = sqlcgen.CountClaudeLinksRow{Origins: 1}
	}
	if err != nil || links.Origins != 1 {
		return none, err
	}
	if ok, err := sessionProxyMatches(proxy, w); err != nil || !ok {
		return none, err
	}
	if ok, err := ownsCCSOrigin(ctx, q, proxy); err != nil || !ok {
		return none, err
	}
	// A prior importer gave the donor to the first fingerprint match.
	// Reimport proves which successful proxy may receive it. Native
	// collection may already have revoked it and saved a separate fact.
	if len(rows) == 2 && links.Aliases == 0 {
		other := rows[1]
		if other.OriginRank == int64(CcsImport) && w.CCSSession != nil && other.EventKey == w.CCSSession.EventKey {
			return mergeCCSSession(ctx, q, proxy, other, *w.CCSSession, a)
		}
		if other.OriginRank == int64(CcsImport) && strings.HasPrefix(other.EventKey, "ccs|claude|proxy|") && proxyAliasConflict(other, a.Value) {
			if err := verifyStandaloneProxy(ctx, q, other); err != nil {
				return none, err
			}
			return revokeProxyAlias(other.ID, a.Value), nil
		}
		return mergeReimportMember(ctx, q, proxy.ID, other, donor, message, "", w.CCSSession)
	}
	if links.Aliases == 0 || strings.Contains(a.Value, "|") || links.Aliases > 1 && (len(rows) != 1 || !validCCSSession(w.CCSSession, a)) {
		return none, nil
	}
	old := donor + "|" + message
	id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: a.Scheme, Value: old})
	if errors.Is(err, sql.ErrNoRows) {
		return none, nil
	}
	if err != nil || id != proxy.ID {
		return none, err
	}
	u := claudeAliasUpgrade{alias: sqlcgen.UpgradeClaudeMessageAliasParams{EventID: id, OldValue: old, NewValue: a.Value}}
	if len(rows) == 1 {
		// A different donor split resolves the warning even when the
		// original file is temporarily empty. Leave the native row alone.
		return u, nil
	}
	// A standalone CCS replay may have created the canonical spelling
	// on a second row before the original proxy's spelling was upgraded.
	// The matcher has resolved competing splits in the complete snapshot.
	// An anonymous old proxy cannot supply that proof on a session-only replay.
	if rows[1].OriginRank == int64(CcsImport) && w.successfulProxy() && validCCSSession(w.CCSSession, a) && links.Messages == 1 {
		merge, err := mergeCCSSession(ctx, q, proxy, rows[1], *w.CCSSession, a)
		if err != nil || merge.mergeFrom == 0 {
			return none, err
		}
		u.mergeFrom = merge.mergeFrom
		return u, nil
	}
	return mergeReimportMember(ctx, q, id, rows[1], donor, message, old, w.CCSSession)
}

func validCCSSession(donor *EventWrite, a EventAlias) bool {
	if donor == nil || donor.Precedence != CcsImport || donor.App != model.ClaudeCode || !nonempty(donor.SessionID) || !nonempty(donor.RecordID) ||
		len(donor.Aliases) != 1 || donor.Aliases[0] != a || model.IdentityPair(*donor.SessionID, *donor.RecordID) != a.Value ||
		len(donor.Origins) != 1 || donor.Origins[0].Kind != "ccs_request" || donor.Origins[0].Key != donor.EventKey {
		return false
	}
	prefix, valid := strings.CutSuffix(donor.EventKey, "|session:"+*donor.RecordID)
	source, claude := strings.CutPrefix(prefix, "ccs|claude|")
	return valid && claude && CCSSessionSource(source)
}

// Both CCS records were imported independently. The complete snapshot
// must reproduce each original row and its single owned origin. Keep the
// successful proxy payload and move the session's alias and audit link.
func mergeCCSSession(ctx context.Context, q *sqlcgen.Queries, proxy, other Row, donor EventWrite, a EventAlias) (claudeAliasUpgrade, error) {
	var none claudeAliasUpgrade
	if !validCCSSession(&donor, a) || !other.MatchesCCSSource(donor) {
		return none, nil
	}
	links, err := q.CountClaudeLinks(ctx, other.ID)
	if err != nil || links.Aliases != 1 || links.Messages != 1 || links.Origins != 1 {
		return none, err
	}
	if owned, err := ownsCCSOrigin(ctx, q, other); err != nil || !owned {
		return none, err
	}
	if hit, err := sessionProxyMatches(proxy, donor); err != nil || !hit {
		return none, err
	}
	return claudeAliasUpgrade{mergeFrom: other.ID, alias: sqlcgen.UpgradeClaudeMessageAliasParams{
		EventID: proxy.ID, NewValue: a.Value,
	}}, nil
}

func mergeReimportMember(ctx context.Context, q *sqlcgen.Queries, id int64, native Row, donor, message, old string, session *EventWrite) (claudeAliasUpgrade, error) {
	var none claudeAliasUpgrade
	if native.OriginRank != int64(NativeLog) || !nonempty(native.SessionID) || !nonempty(native.RecordID) {
		return none, nil
	}
	if message != *native.RecordID {
		return none, nil
	}
	if _, err := q.FindClaudeProxyOrigin(ctx, native.ID); !errors.Is(err, sql.ErrNoRows) {
		return none, err
	}
	tokens, err := native.TokensParsed()
	if err != nil {
		return none, err
	}
	e := claudeUsage(time.Unix(native.TsSeconds, native.TsNanos), native.ModelRaw, native.SessionID, native.RecordID, tokens)
	if ok, err := verifyReimportMember(ctx, q, native, e, donor, session); err != nil || !ok {
		return none, err
	}
	return claudeAliasUpgrade{mergeFrom: id, alias: sqlcgen.UpgradeClaudeMessageAliasParams{
		EventID: native.ID, OldValue: old, NewValue: model.IdentityPair(donor, message),
	}}, nil
}

// Import preserves the native payload. A shared row needs membership
// evidence, not a new choice of representative or project.
func verifyReimportMember(ctx context.Context, q *sqlcgen.Queries, row Row, e model.UsageEvent, donor string, session *EventWrite) (bool, error) {
	links, err := q.CountClaudeLinks(ctx, row.ID)
	if err != nil {
		return false, err
	}
	if links.Messages == 1 {
		if donor != e.SessionID {
			return false, nil
		}
		_, winner, err := readClaudeWinner(ctx, q, row, e, EventWrite{})
		if err != nil || winner != "" || session == nil || row.EventKey != session.EventKey || links.Aliases != 1 || links.Origins < 3 {
			return winner != "", err
		}
		// The still-owned CCS session and both original observations can
		// prove an older promotion without choosing a winner from hashes.
		if !validCCSSession(session, EventAlias{App: model.ClaudeCode, Scheme: "claude-message", Value: model.IdentityPair(donor, e.RecordID)}) {
			return false, nil
		}
		if owned, err := ownsCCSOrigin(ctx, q, row); err != nil || !owned {
			return false, err
		}
		var proof ccsNativeLinks
		return proof.verify(ctx, q, row, *session, links.Origins)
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

func (h *DB) planProxyReimports(ctx context.Context, writes []EventWrite, moves proxyMoves) (map[int]claudeAliasUpgrade, error) {
	var plan map[int]claudeAliasUpgrade
	var snap *ReadSnapshot
	for i, w := range writes {
		if w.cacheRepair != nil {
			if plan == nil {
				plan = make(map[int]claudeAliasUpgrade)
			}
			plan[i] = claudeAliasUpgrade{}
		}
		if !needsAliasReview(w) && w.declaration == nil {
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
		_, _, u, err := moves.reviewImport(ctx, snap.q, w, true)
		if err != nil {
			return nil, err
		}
		if u.alias.EventID != 0 || w.ProxySplit != nil || w.declaration != nil {
			if plan == nil {
				plan = make(map[int]claudeAliasUpgrade)
			}
			plan[i] = u
		}
	}
	return plan, nil
}
