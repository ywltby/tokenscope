package history

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// ClaudeProxySplit describes an interrupted spelling upgrade. A later
// generation put the canonical alias on a second proxy instead of replacing
// the concatenated alias on the first. Both CCS keys and audits must survive.
type ClaudeProxySplit struct {
	first, second, donor EventWrite
	old, canonical       string
	restored, released   Row
	prior                *priorProxyTransfer
	ccsNativeLinks
}

type ccsNativeLinks struct {
	nativeKeys  []string
	winner      string
	initialRead bool
}

var errProxySplit = errors.New("身份冲突：无法核实同一捐赠消息的新旧代理归属")

func (s *ReadSnapshot) ClaudeProxySplit(ctx context.Context, first, second, donor EventWrite) (*ClaudeProxySplit, error) {
	return readProxySplit(ctx, s.q, first, second, donor)
}

// An older repair could move a canonical donor from its own proxy onto
// another tuple's anonymous owner. Only reverse that exact transition.
func (s *ReadSnapshot) PriorClaudeSplit(ctx context.Context, first, second, donor EventWrite) (*ClaudeProxySplit, error) {
	prior, err := s.previousTransfer(ctx, first, second, donor, true)
	if err != nil || prior == nil {
		return nil, err
	}
	c := prior.receiver
	restored := *c.native
	restored.ID, restored.EventKey = prior.sender.ID, first.EventKey
	return &ClaudeProxySplit{first: first, second: second, donor: donor, canonical: c.values[0],
		restored: restored, released: c.raw(), ccsNativeLinks: c.ccsNativeLinks, prior: prior}, nil
}

func readProxySplit(ctx context.Context, q *sqlcgen.Queries, first, second, donor EventWrite) (*ClaudeProxySplit, error) {
	a, old, ok := legacyPair(donor)
	if !ok || !validCCSSession(&donor, a) || !sameText(first.SessionID, donor.SessionID) ||
		first.EventKey == second.EventKey || nonempty(first.RecordID) || nonempty(second.RecordID) {
		return nil, errProxySplit
	}
	lookup := func(w EventWrite, value string) (sqlcgen.ClaudeProxyAliasGenerationRow, error) {
		r, err := q.ClaudeProxyAliasGeneration(ctx, sqlcgen.ClaudeProxyAliasGenerationParams{Value: value, OriginKey: w.EventKey, Model: &w.ModelRaw})
		if errors.Is(err, sql.ErrNoRows) {
			return r, errProxySplit
		}
		return r, err
	}
	original, err := lookup(first, old)
	if err != nil {
		return nil, err
	}
	duplicate, err := lookup(second, a.Value)
	if err != nil {
		return nil, err
	}
	if original.CreatedGeneration >= duplicate.CreatedGeneration || original.EventID == duplicate.EventID {
		return nil, errProxySplit
	}
	p := &ClaudeProxySplit{first: first, second: second, donor: donor, old: old, canonical: a.Value}
	for _, pair := range []struct {
		id     int64
		source EventWrite
	}{{original.EventID, first}, {duplicate.EventID, second}} {
		row, err := q.GetEvent(ctx, pair.id)
		if err != nil {
			return nil, err
		}
		links, err := q.CountClaudeLinks(ctx, pair.id)
		if err != nil {
			return nil, err
		}
		if row.EventKey != pair.source.EventKey || links.Aliases != 1 || links.Messages != 1 {
			return nil, errProxySplit
		}
		raw := simulateImportRow(row.ID, row.EventKey, pair.source)
		if hit, err := legacyProxyHit(ctx, q, raw, donor); err != nil {
			return nil, err
		} else if !hit {
			return nil, errProxySplit
		}
		if pair.id == duplicate.EventID && row.OriginRank == int64(NativeLog) {
			if ok, err := p.verify(ctx, q, Row(row), donor, links.Origins); err != nil {
				return nil, err
			} else if !ok {
				return nil, errProxySplit
			}
			if ok, err := p.canRestore(ctx, q, raw, donor); err != nil {
				return nil, err
			} else if !ok {
				return nil, errProxyPayload
			}
			// Preserve the terminal payload as a unit, including project,
			// exact tiers and all owned positions. Never infer a new winner.
			p.restored = Row(row)
			p.restored.ID, p.restored.EventKey = original.EventID, first.EventKey
			p.released = raw
			continue
		}
		if row.OriginRank != int64(CcsImport) || links.Origins != 1 || !rowContentEqual(Row(row), pair.source) {
			return nil, errProxySplit
		}
		if pair.id == original.EventID {
			p.restored = Row(row)
		} else {
			p.released = Row(row)
		}
	}
	return p, nil
}

// A CCS promotion can predate winner tracking. Only verify membership:
// keep the entire native payload, never reconstruct project or tiers from
// the origin hashes. Account for all links, including the original CCS key.
func (p *ccsNativeLinks) verify(ctx context.Context, q *sqlcgen.Queries, r Row, d EventWrite, origins int64) (bool, error) {
	if !nonempty(d.SessionID) || !nonempty(d.RecordID) || !sameText(r.SessionID, d.SessionID) || !sameText(r.RecordID, d.RecordID) {
		return false, nil
	}
	t, err := r.TokensParsed()
	if err != nil {
		return false, err
	}
	terminal := claudeUsage(time.Unix(r.TsSeconds, r.TsNanos), r.ModelRaw, r.SessionID, r.RecordID, t)
	initial := claudeUsage(d.TS, d.ModelRaw, d.SessionID, d.RecordID, d.Tokens)
	winner, err := q.GetMeta(ctx, claudeWinnerKey(r.ID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	saved := err == nil
	var verified, initialRead bool
	err = visitNativeOrigins(ctx, q, r.ID, model.ClaudeCode, func(k string) bool {
		_, first := verifiedPosition(initial, k)
		_, final := verifiedPosition(terminal, k)
		if !first && !final {
			return false
		}
		initialRead = initialRead || first
		verified = verified || final && (!saved || k == winner)
		p.nativeKeys = append(p.nativeKeys, k)
		return true
	})
	if err != nil {
		return false, err
	}
	if !verified || !saved && len(p.nativeKeys) > 1 && !initialRead || int64(len(p.nativeKeys))+1 != origins {
		return false, nil
	}
	p.winner = winner
	p.initialRead = initialRead
	return true, nil
}

// Project the same two rows used by the transaction. Only the original
// owner has a second hit for this donor. The released proxy may separately
// need to merge with another already imported session or native terminal.
func (p *ClaudeProxySplit) project(w EventWrite, rows []Row) ([]Row, error) {
	if w.EventKey == p.first.EventKey && len(rows) == 2 && rows[0].ID == p.restored.ID && rows[1].ID == p.released.ID &&
		len(w.Aliases) == 1 && w.Aliases[0].Value == p.canonical {
		return []Row{p.restored}, nil
	}
	if w.EventKey == p.second.EventKey && len(rows) > 0 && rows[0].ID == p.released.ID {
		rows[0] = p.released
		return rows, nil
	}
	return nil, errProxySplit
}

func (p *ClaudeProxySplit) apply(ctx context.Context, q *sqlcgen.Queries, summary *WriteSummary) error {
	if p.prior != nil {
		if err := p.prior.check(ctx, q, p.first, true); err != nil {
			return err
		}
	} else {
		check, err := readProxySplit(ctx, q, p.first, p.second, p.donor)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(p, check) {
			return errProxySplit
		}
	}
	from, to := p.released.ID, p.restored.ID
	if err := revokeProxyAlias(from, p.canonical).apply(ctx, q, summary); err != nil {
		return err
	}
	if p.prior != nil {
		n, err := q.AddAlias(ctx, sqlcgen.AddAliasParams{EventID: to, App: model.ClaudeCode.String(), Scheme: "claude-message", Value: p.canonical, CreatedGeneration: p.prior.generation})
		if err != nil {
			return err
		}
		if n != 1 {
			return errProxySplit
		}
		summary.AliasesAdded++
	} else {
		u := claudeAliasUpgrade{alias: sqlcgen.UpgradeClaudeMessageAliasParams{EventID: to, OldValue: p.old, NewValue: p.canonical}}
		if err := u.apply(ctx, q, summary); err != nil {
			return err
		}
	}
	if len(p.nativeKeys) == 0 {
		return nil
	}
	// The original row has just been verified against first in this transaction.
	if err := rememberProxy(ctx, q, simulateImportRow(to, p.first.EventKey, p.first)); err != nil {
		return err
	}
	if err := q.DeleteMeta(ctx, proxyProofKey(from)); err != nil {
		return err
	}
	if err := q.DeleteMeta(ctx, claudeWinnerKey(from)); err != nil {
		return err
	}
	if err := p.transfer(ctx, q, from, to); err != nil {
		return err
	}
	if err := updateEventRow(ctx, q, p.restored); err != nil {
		return err
	}
	return updateEventRow(ctx, q, p.released)
}

// Callers clear all outgoing winners first, including in a chain.
func (p *ccsNativeLinks) transfer(ctx context.Context, q *sqlcgen.Queries, from, to int64) error {
	for _, key := range p.nativeKeys {
		if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{Kind: "native_file", OriginKey: key, Keeper: to, PreviousOwner: from}); err != nil {
			return err
		}
	}
	if p.winner != "" {
		return saveClaudeWinner(ctx, q, to, p.winner)
	}
	return nil
}
