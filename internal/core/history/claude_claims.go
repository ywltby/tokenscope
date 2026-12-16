package history

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

// ClaudeProxyClaims is a snapshot of a reproduced proxy in an allocation.
// Shared by the moves out of that proxy, never persisted as an origin.
type ClaudeProxyClaims struct {
	id, generation int64
	proxy          EventWrite
	values         []string
	legacy         map[string]string
	native         *Row
	overwritten    *Row // a later session replaced the proxy, with all receipts still attached
	restorable     bool
	sessionKeys    map[string]string // message alias -> separately imported CCS session
	donors         []EventWrite
	reanchor       bool
	ccsNativeLinks
}

func (c *ClaudeProxyClaims) Multiple() bool { return len(c.values) > 1 }

// A new donor alone cannot move an unverified native winner.
func (c *ClaudeProxyClaims) CanReassign() bool { return c.native == nil || c.restorable }

// Generation is negative when the aliases came from different batches.
func (c *ClaudeProxyClaims) Generation() int64 { return c.generation }

func (s *ReadSnapshot) ClaudeProxyClaims(ctx context.Context, proxy EventWrite, donors, declared []EventWrite) (*ClaudeProxyClaims, error) {
	values := make([]string, len(donors))
	for i := range donors {
		if len(donors[i].Aliases) != 1 || !validCCSSession(&donors[i], donors[i].Aliases[0]) {
			return nil, nil
		}
		values[i] = donors[i].Aliases[0].Value
		if len(declared) != 0 {
			proxy.Aliases = append(proxy.Aliases, donors[i].Aliases[0])
		}
	}
	if len(declared) != 0 {
		d, err := readDeclaration(ctx, s.q, proxy, declared)
		if err != nil {
			return nil, err
		}
		proxy.declaration = d
	}
	slices.Sort(values)
	return readProxyClaims(ctx, s.q, proxy, slices.Compact(values), donors)
}

func readProxyClaims(ctx context.Context, q *sqlcgen.Queries, proxy EventWrite, values []string, donors []EventWrite) (*ClaudeProxyClaims, error) {
	if len(values) == 0 || len(donors) != len(values) || nonempty(proxy.RecordID) {
		return nil, nil
	}
	// The first observation keeps its event key. The proxy can arrive
	// later and be represented only by its independently owned origin.
	id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "ccs_request", OriginKey: proxy.EventKey})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var links sqlcgen.CountClaudeLinksRow
	var r sqlcgen.UsageEvent
	if d := proxy.declaration; d != nil {
		// The declaration restores the proxy key and normalizes the
		// residual aliases before ordinary donations run.
		if d.before.ID != id {
			return nil, errDeclaration
		}
		links, r = d.remaining, sqlcgen.UsageEvent(d.raw)
	} else {
		links, err = q.CountClaudeLinks(ctx, id)
		if err != nil {
			return nil, err
		}
		r, err = q.GetEvent(ctx, id)
	}
	if err != nil || links.Aliases != int64(len(values)) {
		return nil, err
	}
	c := &ClaudeProxyClaims{id: id, proxy: proxy, values: values}
	if c.Multiple() {
		c.donors = donors // Verify the whole set again before moving its first alias.
	}
	seen := make(map[string]bool, len(values))
	for i, value := range values {
		params := sqlcgen.ClaudeProxyAliasGenerationParams{Value: value, OriginKey: proxy.EventKey, Model: &proxy.ModelRaw}
		a, err := q.ClaudeProxyAliasGeneration(ctx, params)
		if errors.Is(err, sql.ErrNoRows) && !strings.Contains(value, "|") {
			session, message, ok := decodeClaudeMessage(value)
			if !ok || conflictingDonor(proxy.SessionID, session) {
				return nil, nil
			}
			params.Value = session + "|" + message
			a, err = q.ClaudeProxyAliasGeneration(ctx, params)
			if c.legacy == nil {
				c.legacy = make(map[string]string)
			}
			c.legacy[value] = params.Value
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil || a.EventID != id || a.CreatedGeneration < 0 || seen[params.Value] {
			return nil, err
		}
		seen[params.Value] = true
		if i == 0 {
			c.generation = a.CreatedGeneration
		} else if a.CreatedGeneration != c.generation {
			c.generation = -1
		}
	}
	donor := donors[0]
	single := !c.Multiple() && len(donor.Aliases) == 1 && donor.Aliases[0].Value == values[0] &&
		validCCSSession(&donor, donor.Aliases[0])
	// An independently imported session follows its verified message.
	// Count every other origin against the usual strict proxy proof.
	primarySession := false
	if links.Origins > 1 {
		if err := c.findSessionOrigins(ctx, q, donors); err != nil {
			return nil, err
		}
		for _, key := range c.sessionKeys {
			primarySession = primarySession || key == r.EventKey
		}
		links.Origins -= int64(len(c.sessionKeys))
	}
	c.reanchor = r.EventKey != proxy.EventKey
	if c.reanchor {
		// Never take a primary key held by a different fact.
		if _, err := q.FindEventByKey(ctx, proxy.EventKey); !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if links.Origins == 1 && r.OriginRank == int64(CcsImport) && (!c.reanchor || primarySession) {
		if rowContentEqual(Row(r), proxy) {
			return c, nil
		}
		if primarySession && c.Multiple() && len(c.sessionKeys) == len(values) && proxy.successfulProxy() {
			for _, d := range donors {
				if d.EventKey != r.EventKey && rowContentEqual(Row(r), d) {
					row := Row(r)
					c.overwritten = &row
					return c, nil
				}
			}
		}
	}
	// Only the sole message of a related proxy can bring a native
	// payload. Never split a multi-message native representative.
	if !single || r.OriginRank != int64(NativeLog) {
		return nil, nil
	}
	if ok, err := legacyProxyMatches(c.raw(), donor); err != nil || !ok {
		return nil, err
	}
	row := Row(r)
	if ok, err := c.verify(ctx, q, row, donor, links.Origins); err != nil || !ok {
		return nil, err
	}
	if c.reanchor && !primarySession && !slices.Contains(c.nativeKeys, r.EventKey) {
		return nil, nil
	}
	c.native = &row
	c.restorable, err = c.canRestore(ctx, q, c.raw(), donor)
	return c, err
}

func (c *ClaudeProxyClaims) raw() Row { return simulateImportRow(c.id, c.proxy.EventKey, c.proxy) }

// A chain can hand B's message to C and C's to D. Restore all vacated
// proxies before processing any of the donations, and attach the original
// native readings after every target (possibly new) has an event ID.
// A single-message owner is vacated even when its payload is still raw.
// Track it so a separate observation can merge after the alias is gone.
type proxyMoves map[int64]*EventWrite

func collectProxyMoves(writes []EventWrite) (proxyMoves, error) {
	var moves proxyMoves
	for i := range writes {
		w := &writes[i]
		c := w.PreviousProxy
		if c == nil || c.Multiple() && c.overwritten == nil {
			continue
		}
		if c.overwritten != nil && moves[c.id] != nil && moves[c.id].PreviousProxy == c {
			continue
		}
		if !c.CanReassign() {
			return nil, errProxyPayload
		}
		if !proxyReimportCandidate(*w) || len(w.Aliases) != 1 || w.ProxySplit != nil || moves[c.id] != nil ||
			!validCCSSession(w.CCSSession, w.Aliases[0]) {
			return nil, errors.New("身份冲突：无法核实被重新分配的原生消息")
		}
		if moves == nil {
			moves = make(proxyMoves)
		}
		moves[c.id] = w
	}
	return moves, nil
}

func (moves proxyMoves) release(ctx context.Context, q *sqlcgen.Queries) error {
	for id, w := range moves {
		if w.PreviousProxy.native == nil && !w.PreviousProxy.reanchor {
			continue
		}
		if err := updateEventRow(ctx, q, w.PreviousProxy.raw()); err != nil {
			return err
		}
		if err := q.DeleteMeta(ctx, proxyProofKey(id)); err != nil {
			return err
		}
		if err := q.DeleteMeta(ctx, claudeWinnerKey(id)); err != nil {
			return err
		}
	}
	return nil
}

func (moves proxyMoves) restore(ctx context.Context, q *sqlcgen.Queries) error {
	for from, w := range moves {
		c := w.PreviousProxy
		if c.native == nil {
			continue
		}
		a := w.Aliases[0]
		to, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value})
		if err != nil {
			return err
		}
		target, err := q.GetEvent(ctx, to)
		if err != nil {
			return err
		}
		if from == to || !Row(target).MatchesCCSSource(*w) {
			return errNeedsCorrectionBackup
		}
		if err := rememberProxy(ctx, q, Row(target)); err != nil {
			return err
		}
		if err := c.transfer(ctx, q, from, to); err != nil {
			return err
		}
		row := *c.native
		row.ID, row.EventKey = to, w.EventKey
		if err := updateEventRow(ctx, q, row); err != nil {
			return err
		}
	}
	return nil
}

// Validate the whole set in the transaction before revoking its first
// alias. A later move in the same batch will see a smaller set.
func verifyProxyClaims(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite) error {
	checked := make(map[*ClaudeProxyClaims]bool)
	for _, w := range writes {
		if w.cacheRepair != nil {
			if err := w.cacheRepair.check(ctx, q, w, false); err != nil {
				return err
			}
		}
		c := w.PreviousProxy
		if c == nil || checked[c] {
			continue
		}
		donors := c.donors
		if !c.Multiple() && w.CCSSession != nil {
			donors = []EventWrite{*w.CCSSession}
		}
		current, err := readProxyClaims(ctx, q, c.proxy, c.values, donors)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(c, current) {
			return errors.New("身份冲突：旧代理的消息归属已变化，请重新预览")
		}
		checked[c] = true
	}
	return nil
}

// readHits visits the target key and origin first, then the single donor
// alias. A new target therefore has just one hit, the previous owner.
func (c *ClaudeProxyClaims) reassign(ctx context.Context, q *sqlcgen.Queries, w EventWrite, rows []Row, moves proxyMoves) (claudeAliasUpgrade, error) {
	var none claudeAliasUpgrade
	conflict := errors.New("身份冲突：无法核实原代理与新代理的消息归属")
	if len(rows) == 0 || len(rows) > 2 || rows[len(rows)-1].ID != c.id || len(w.Aliases) != 1 ||
		!validCCSSession(w.CCSSession, w.Aliases[0]) ||
		w.EventKey == c.proxy.EventKey || len(w.Origins) != 1 || w.Origins[0].Kind != "ccs_request" || w.Origins[0].Key != w.EventKey {
		return none, conflict
	}
	a := w.Aliases[0]
	if _, found := slices.BinarySearch(c.values, a.Value); !found {
		return none, conflict
	}
	previous := rows[len(rows)-1]
	if c.reanchor && c.Multiple() {
		previous.EventKey = c.proxy.EventKey
	}
	if ok, err := legacyProxyHit(ctx, q, previous, *w.CCSSession); err != nil {
		return none, err
	} else if !ok {
		return none, conflict
	}
	if len(rows) == 1 {
		if ok, err := legacyProxyMatches(simulateImportRow(0, w.EventKey, w), *w.CCSSession); err != nil {
			return none, err
		} else if !ok {
			return none, conflict
		}
	} else {
		target := rows[0]
		if !target.MatchesCCSSource(w) {
			return none, conflict
		}
		if ok, err := legacyProxyHit(ctx, q, target, *w.CCSSession); err != nil {
			return none, err
		} else if !ok {
			return none, conflict
		}
		if _, released := moves[target.ID]; !released {
			if err := verifyStandaloneProxy(ctx, q, target); err != nil {
				return none, err
			}
		}
	}
	if old := c.legacy[a.Value]; old != "" && c.proxy.declaration == nil {
		return revokeProxyAlias(c.id, old), nil
	}
	return revokeProxyAlias(c.id, a.Value), nil
}
