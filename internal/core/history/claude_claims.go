package history

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

// ClaudeProxyClaims is a snapshot of a reproduced proxy in an allocation.
// Shared by the moves out of that proxy, never persisted as an origin.
type ClaudeProxyClaims struct {
	id, generation int64
	proxy          EventWrite
	values         []string
	native         *Row
	ccsNativeLinks
}

func (c *ClaudeProxyClaims) Multiple() bool { return len(c.values) > 1 }

// Generation is negative when the aliases came from different batches.
func (c *ClaudeProxyClaims) Generation() int64 { return c.generation }

func (s *ReadSnapshot) ClaudeProxyClaims(ctx context.Context, proxy EventWrite, values []string, donor EventWrite) (*ClaudeProxyClaims, error) {
	values = slices.Clone(values)
	slices.Sort(values)
	return readProxyClaims(ctx, s.q, proxy, slices.Compact(values), donor)
}

func readProxyClaims(ctx context.Context, q *sqlcgen.Queries, proxy EventWrite, values []string, donor EventWrite) (*ClaudeProxyClaims, error) {
	if len(values) == 0 || nonempty(proxy.RecordID) {
		return nil, nil
	}
	id, err := q.FindEventByKey(ctx, proxy.EventKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	links, err := q.CountClaudeLinks(ctx, id)
	if err != nil || links.Aliases != int64(len(values)) {
		return nil, err
	}
	c := &ClaudeProxyClaims{id: id, proxy: proxy, values: values}
	for i, value := range values {
		a, err := q.ClaudeProxyAliasGeneration(ctx, sqlcgen.ClaudeProxyAliasGenerationParams{Value: value, OriginKey: proxy.EventKey, Model: &proxy.ModelRaw})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil || a.EventID != id || a.CreatedGeneration < 0 {
			return nil, err
		}
		if i == 0 {
			c.generation = a.CreatedGeneration
		} else if a.CreatedGeneration != c.generation {
			c.generation = -1
		}
	}
	r, err := q.GetEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	if links.Origins == 1 && Row(r).MatchesCCSSource(proxy) {
		return c, nil
	}
	// Only the sole message of a related proxy can bring a native
	// payload. Never split a multi-message native representative.
	if c.Multiple() || r.OriginRank != int64(NativeLog) || len(donor.Aliases) != 1 ||
		donor.Aliases[0].Value != values[0] || !validCCSSession(&donor, donor.Aliases[0]) {
		return nil, nil
	}
	if ok, err := legacyProxyMatches(c.raw(), donor); err != nil || !ok {
		return nil, err
	}
	row := Row(r)
	if ok, err := c.verify(ctx, q, row, donor, links.Origins); err != nil || !ok {
		return nil, err
	}
	c.native = &row
	return c, nil
}

func (c *ClaudeProxyClaims) raw() Row { return simulateImportRow(c.id, c.proxy.EventKey, c.proxy) }

// A chain can hand B's message to C and C's to D. Restore all vacated
// proxies before processing any of the donations, and attach the original
// native readings after every target (possibly new) has an event ID.
type nativeProxyMoves map[int64]*EventWrite

func nativeMoves(writes []EventWrite) (nativeProxyMoves, error) {
	var moves nativeProxyMoves
	for i := range writes {
		w := &writes[i]
		c := w.PreviousProxy
		if c == nil || c.native == nil {
			continue
		}
		if !proxyReimportCandidate(*w) || len(w.Aliases) != 1 || w.ProxySplit != nil || moves[c.id] != nil ||
			!validCCSSession(w.CCSSession, w.Aliases[0]) {
			return nil, errors.New("身份冲突：无法核实被重新分配的原生消息")
		}
		if moves == nil {
			moves = make(nativeProxyMoves)
		}
		moves[c.id] = w
	}
	return moves, nil
}

func (moves nativeProxyMoves) release(ctx context.Context, q *sqlcgen.Queries) error {
	for id, w := range moves {
		if err := updateEventRow(ctx, q, w.PreviousProxy.raw()); err != nil {
			return err
		}
		if err := q.DeleteMeta(ctx, claudeWinnerKey(id)); err != nil {
			return err
		}
	}
	return nil
}

func (moves nativeProxyMoves) restore(ctx context.Context, q *sqlcgen.Queries) error {
	for from, w := range moves {
		c := w.PreviousProxy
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
		c := w.PreviousProxy
		if c == nil || checked[c] {
			continue
		}
		var donor EventWrite
		if w.CCSSession != nil {
			donor = *w.CCSSession
		}
		current, err := readProxyClaims(ctx, q, c.proxy, c.values, donor)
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
func (c *ClaudeProxyClaims) reassign(ctx context.Context, q *sqlcgen.Queries, w EventWrite, rows []Row, moves nativeProxyMoves) (claudeAliasUpgrade, error) {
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
	if ok, err := legacyProxyHit(ctx, q, rows[len(rows)-1], *w.CCSSession); err != nil {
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
	return revokeProxyAlias(c.id, a.Value), nil
}
