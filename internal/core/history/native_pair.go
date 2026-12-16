package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// Only a real, newly encoded pair may consult its ambiguous legacy spelling.
// It is a lookup hint, never proof that two tuples are the same.
func legacyPair(w EventWrite) (EventAlias, string, bool) {
	if !nonempty(w.SessionID) {
		return EventAlias{}, "", false
	}
	first, second := *w.SessionID, queryText(w.RecordID, "")
	var scheme string
	switch w.App {
	case model.ClaudeCode:
		scheme = "claude-message"
	case model.WorkBuddy, model.WorkBuddyAI:
		scheme = "workbuddy-message"
	case model.Codex:
		if !weakCodex(w) {
			return EventAlias{}, "", false
		}
		scheme, second = "codex-usage", w.ModelRaw
	default:
		return EventAlias{}, "", false
	}
	if second == "" || (!strings.Contains(first, "|") && !strings.Contains(second, "|")) {
		return EventAlias{}, "", false
	}
	old := first + "|" + second
	next := model.IdentityPair(first, second)
	if w.App == model.Codex {
		t := w.Tokens
		old += fmt.Sprintf("|%d|%d|%d|%d", t.Input, t.Output, t.CacheWrite, t.CacheRead)
		next = model.CodexUsageAlias(first, second, t)
	}
	a := EventAlias{App: w.App, Scheme: scheme, Value: next}
	return a, old, slices.Contains(w.Aliases, a)
}

func legacyPairHit(ctx context.Context, q *sqlcgen.Queries, w EventWrite) (Row, bool, error) {
	a, old, ok := legacyPair(w)
	if !ok {
		return Row{}, false, nil
	}
	id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: a.Scheme, Value: old})
	if errors.Is(err, sql.ErrNoRows) {
		return Row{}, false, nil
	}
	if err != nil {
		return Row{}, false, err
	}
	r, err := q.GetEvent(ctx, id)
	if err != nil || r.App != w.App.String() || !sameText(r.SessionID, w.SessionID) || !sameText(r.RecordID, w.RecordID) {
		return Row{}, false, err
	}
	if weakCodex(w) {
		t, err := Row(r).TokensParsed()
		if err != nil || r.ModelRaw != w.ModelRaw || t != w.Tokens {
			return Row{}, false, err
		}
	}
	return Row(r), true, nil
}

// Older CCS imports retained the donated alias but dropped the donor's
// IDs. Check the verified native reading against the proxy at CCS precision.
func legacyProxyHit(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite) (bool, error) {
	if ok, err := legacyProxyMatches(row, w); !ok || err != nil {
		return false, err
	}
	return ownsCCSOrigin(ctx, q, row)
}

func legacyProxyMatches(row Row, w EventWrite) (bool, error) {
	if row.App != model.ClaudeCode.String() || row.OriginRank != int64(CcsImport) ||
		!strings.HasPrefix(row.EventKey, "ccs|claude|proxy|") || nonempty(row.RecordID) ||
		(nonempty(row.SessionID) && !sameText(row.SessionID, w.SessionID)) ||
		row.TsNanos != 0 || !CCSProxyCompatible(row.TsSeconds, w.TS.Unix(), row.ModelRaw, w.ModelRaw) {
		return false, nil
	}
	t, err := row.TokensParsed()
	if err != nil || t.Input != w.Tokens.Input || t.Output != w.Tokens.Output ||
		t.CacheRead != w.Tokens.CacheRead || w.Tokens.CacheWrite != 0 && t.CacheWrite != w.Tokens.CacheWrite {
		return false, err
	}
	return true, nil
}

func ownsCCSOrigin(ctx context.Context, q *sqlcgen.Queries, row Row) (bool, error) {
	owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "ccs_request", OriginKey: row.EventKey})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return owner == row.ID, err
}

// Older collectors could attach two native positions to one fact. Keep the
// prior row even if no matching position survives. In that case we must not
// retry a full backup on every collection. Claude rejected conflicting
// positions, so its old aliases need lookup only.
type pairConflict struct {
	keeper    int64
	positions []string
	owner     int64
	winner    string
	reanchor  bool
	alias     EventAlias
	moveAlias bool
}

func mayHaveMergedAliases(w EventWrite) bool {
	if w.Precedence != NativeLog || len(w.Aliases) != 1 || len(w.Origins) != 1 ||
		!(weakCodex(w) || w.App == model.WorkBuddy || w.App == model.WorkBuddyAI) {
		return false
	}
	return len(w.WorkBuddyObservations) > 0 || positionedUsage(w.App, w.TS, w.ModelRaw, w.SessionID, w.RecordID, w.Tokens).HasFingerprintSeparator()
}

// At a reused file position the pre-framing collector could attach two
// distinct aliases to a single origin. Keep that origin with its payload.
// Only move the other alias when both tuples reproduce the old wire.
func collidedFingerprint(ctx context.Context, q *sqlcgen.Queries, w EventWrite, batch workBuddyBatch) (pairConflict, error) {
	e, ok := rankedObservation(w)
	if !ok || e.SessionID == "" {
		return pairConflict{}, nil
	}
	alias := func(v model.UsageEvent) EventAlias {
		if weakCodex(w) {
			return EventAlias{App: w.App, Scheme: "codex-usage", Value: model.CodexUsageAlias(v.SessionID, v.Model, w.Tokens)}
		}
		scheme, value, _ := v.NativeIdentity()
		return EventAlias{App: w.App, Scheme: scheme, Value: value}
	}
	a := w.Aliases[0]
	if a != alias(e) {
		return pairConflict{}, nil
	}
	reads := []model.UsageEvent{e}
	if !weakCodex(w) {
		for _, v := range w.WorkBuddyObservations {
			if v.Agent == w.App && v.SessionID == e.SessionID && v.RecordID == e.RecordID && v.HasFingerprintSeparator() && v.SourcePath != "" {
				reads = append(reads, v)
			}
		}
	}
	lookup := func(a EventAlias) (int64, error) {
		return q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value})
	}
	id, err := lookup(a)
	if errors.Is(err, sql.ErrNoRows) {
		return pairConflict{}, nil
	}
	if err != nil {
		return pairConflict{}, err
	}
	r, err := q.GetEvent(ctx, id)
	if err != nil || r.App != w.App.String() || r.OriginRank != int64(NativeLog) ||
		!nonempty(r.SessionID) || weakCodex(w) == nonempty(r.RecordID) {
		return pairConflict{}, err
	}
	// WorkBuddy's model can change for a single message, but two messages
	// in the same session can also share the old unframed fingerprint.
	conflict := pairConflict{owner: id, alias: a, moveAlias: true}
	if sameText(r.SessionID, w.SessionID) && (weakCodex(w) || sameText(r.RecordID, w.RecordID)) {
		if weakCodex(w) {
			return pairConflict{}, nil
		}
		// A partial split may already own the alias and the last
		// position while earlier framed origins still point elsewhere.
		foreign, err := foreignWorkBuddyOwner(ctx, q, id, reads)
		if err == nil && foreign == 0 && batch != nil {
			foreign, err = batch.strandedOwner(ctx, q, id, reads)
		}
		if err != nil || foreign == 0 {
			return pairConflict{}, err
		}
		conflict.keeper, conflict.owner = id, foreign
		id = foreign
		r, err = q.GetEvent(ctx, id)
		if err != nil || r.App != w.App.String() || r.OriginRank != int64(NativeLog) || !nonempty(r.SessionID) || !nonempty(r.RecordID) ||
			sameText(r.SessionID, w.SessionID) && sameText(r.RecordID, w.RecordID) {
			return pairConflict{}, err
		}
	}
	t, err := Row(r).TokensParsed()
	if err != nil {
		return conflict, err
	}
	old := positionedUsage(w.App, time.Unix(r.TsSeconds, r.TsNanos), r.ModelRaw, r.SessionID, r.RecordID, t)
	wire := old.Model + "\x1f" + old.SessionID + "\x1f" + old.RecordID
	var matching model.UsageEvent
	for _, v := range reads {
		if v.TS.Equal(old.TS) && v.TokenCounts() == t && wire == v.Model+"\x1f"+v.SessionID+"\x1f"+v.RecordID {
			matching = v
		}
		conflict.positions = append(conflict.positions, v.NativeSourceKey())
	}
	// Equal terminals can reproduce the legacy wire without reproducing
	// the original event key. In that case verify the earlier readings.
	anchor, anchored := storedPosition(old, r.EventKey)
	if matching.SessionID == "" || !anchored || anchor.LegacyNativeSourceKey() != r.EventKey {
		if weakCodex(w) {
			return conflict, nil
		}
		// A prior scan may have advanced the shared payload to a new
		// model. Verify the old positions as well as the stored terminal.
		prior, ok, err := conflict.overwrittenWorkBuddy(ctx, q, r.EventKey, old, reads, batch)
		if err != nil || !ok {
			return conflict, err
		}
		old = prior
	} else if !weakCodex(w) {
		if _, _, err := conflict.collectWorkBuddyOrigins(ctx, q, old, matching); err != nil {
			return conflict, err
		}
	}
	retained := alias(old)
	owner, err := lookup(retained)
	if errors.Is(err, sql.ErrNoRows) && !weakCodex(w) && !strings.Contains(retained.Value, "|") {
		// Before the first write the retained row can still own the
		// unescaped alias. Its stored IDs determine the exact split.
		retained.Value = old.SessionID + "|" + old.RecordID
		owner, err = lookup(retained)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return conflict, nil
	}
	if err != nil || owner != id {
		return conflict, err
	}
	origin, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: r.EventKey})
	if errors.Is(err, sql.ErrNoRows) {
		return conflict, nil
	}
	if err == nil && origin == id {
		conflict.winner = r.EventKey
	}
	return conflict, err
}

func (p *pairConflict) overwrittenWorkBuddy(ctx context.Context, q *sqlcgen.Queries, key string, terminal model.UsageEvent, reads []model.UsageEvent, batch workBuddyBatch) (model.UsageEvent, bool, error) {
	var none model.UsageEvent
	id := p.owner
	if _, ok, err := previousPosition(ctx, q, id, terminal); err != nil || !ok {
		return none, false, err
	}
	for _, v := range reads {
		if !v.HasFingerprintSeparator() {
			continue
		}
		raw, ok := strings.CutSuffix(v.Model+"\x1f"+v.SessionID+"\x1f"+v.RecordID, "\x1f"+terminal.SessionID+"\x1f"+terminal.RecordID)
		if !ok || raw == "" {
			continue
		}
		prior := v
		prior.Model, prior.SessionID, prior.RecordID = raw, terminal.SessionID, terminal.RecordID
		prior, ok = storedPosition(prior, key)
		if !ok || prior.LegacyNativeSourceKey() != key {
			continue
		}
		// Direct upgrades may lack framed origins. In that case require
		// both exact original readings in this batch as well as the
		// stored terminal, legacy anchor and both owned aliases.
		retained, moved, err := p.collectWorkBuddyOrigins(ctx, q, prior, v)
		if err != nil || (!retained || !moved) && !batch.contains(prior) {
			return none, false, err
		}
		return prior, true, nil
	}
	return none, false, nil
}

// A reread may have shifted lines or moved files. Transfer all framed
// positions that reproduce the displaced reading, never the shared key.
func (p *pairConflict) collectWorkBuddyOrigins(ctx context.Context, q *sqlcgen.Queries, prior, v model.UsageEvent) (retained, moved bool, err error) {
	err = visitNativeOrigins(ctx, q, p.owner, v.Agent, func(pos string) bool {
		if _, ok := verifiedPosition(prior, pos); ok {
			retained = true
		} else if _, ok := verifiedPosition(v, pos); ok {
			moved = true
			p.positions = append(p.positions, pos)
		}
		return true
	})
	return retained, moved, err
}

func foreignWorkBuddyOwner(ctx context.Context, q *sqlcgen.Queries, keeper int64, reads []model.UsageEvent) (int64, error) {
	var foreign int64
	for _, v := range reads {
		id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: v.NativeSourceKey()})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if id == keeper {
			continue
		}
		if foreign != 0 && foreign != id {
			return 0, errors.New("历史请求的来源指向多个事件，取消拆分")
		}
		foreign = id
	}
	return foreign, nil
}

func collidedPair(ctx context.Context, q *sqlcgen.Queries, w EventWrite, batch workBuddyBatch) (pairConflict, error) {
	if mayHaveMergedAliases(w) {
		if conflict, err := collidedFingerprint(ctx, q, w, batch); err != nil || conflict.owner != 0 {
			return conflict, err
		}
	}
	a, _, possible := legacyPair(w)
	if !possible || w.App == model.ClaudeCode || len(w.Origins) != 1 {
		return pairConflict{}, nil
	}
	if _, ok := rankedObservation(w); !ok {
		return pairConflict{}, nil
	}
	id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: w.EventKey})
	if errors.Is(err, sql.ErrNoRows) {
		return pairConflict{}, nil
	}
	if err != nil {
		return pairConflict{}, err
	}
	r, err := q.GetEvent(ctx, id)
	if err != nil || r.App != w.App.String() || r.OriginRank != int64(NativeLog) || !nonempty(r.SessionID) || sameText(r.SessionID, w.SessionID) {
		return pairConflict{}, err
	}
	t, err := Row(r).TokensParsed()
	if err != nil {
		return pairConflict{}, err
	}
	if weakCodex(w) {
		if nonempty(r.RecordID) || t != w.Tokens || *r.SessionID+"|"+r.ModelRaw != *w.SessionID+"|"+w.ModelRaw {
			return pairConflict{}, nil
		}
	} else if !nonempty(r.RecordID) || *r.SessionID+"|"+*r.RecordID != *w.SessionID+"|"+*w.RecordID {
		return pairConflict{}, nil
	}
	conflict := pairConflict{owner: id, reanchor: r.EventKey == w.EventKey, alias: a}
	old := positionedUsage(w.App, time.Unix(r.TsSeconds, r.TsNanos), r.ModelRaw, r.SessionID, r.RecordID, t)
	prior, proven, err := previousPosition(ctx, q, id, old)
	if proven && prior.NativeSourceKey() != w.EventKey {
		conflict.winner = prior.NativeSourceKey()
	}
	return conflict, err
}

// Move only the proven losing origin, preserving the row ID and metadata.
// The ordinary writer installs the new alias in the same transaction.
func (p pairConflict) split(ctx context.Context, q *sqlcgen.Queries, w EventWrite, summary *WriteSummary) error {
	if p.moveAlias {
		id := p.keeper
		if id == 0 {
			var err error
			id, err = insertEvent(ctx, q, w)
			if err != nil {
				return err
			}
			summary.Inserted++
			summary.InsertedTokens = summary.InsertedTokens.AddCounts(w.Tokens)
		}
		for _, key := range p.positions {
			if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{Keeper: id, PreviousOwner: p.owner,
				Kind: "native_file", OriginKey: key}); err != nil {
				return err
			}
		}
		if p.keeper != 0 {
			return nil
		}
		return q.TransferAlias(ctx, sqlcgen.TransferAliasParams{Keeper: id, PreviousOwner: p.owner,
			App: w.App.String(), Scheme: p.alias.Scheme, Value: p.alias.Value})
	}
	if p.reanchor {
		n, err := q.ReanchorNativePair(ctx, sqlcgen.ReanchorNativePairParams{WinnerKey: p.winner, ID: p.owner, PreviousKey: w.EventKey})
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("历史请求的来源已改变，取消拆分")
		}
	}
	id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: p.alias.Scheme, Value: p.alias.Value})
	if errors.Is(err, sql.ErrNoRows) {
		id, err = insertEvent(ctx, q, w)
		if err != nil {
			return err
		}
		summary.Inserted++
		summary.InsertedTokens = summary.InsertedTokens.AddCounts(w.Tokens)
	} else if err != nil {
		return err
	} else {
		r, err := q.GetEvent(ctx, id)
		if err != nil {
			return err
		}
		if id == p.owner || r.App != w.App.String() || !sameText(r.SessionID, w.SessionID) || !sameText(r.RecordID, w.RecordID) {
			return errors.New("历史别名与请求身份不符，取消拆分")
		}
	}
	return q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{Keeper: id, Kind: "native_file", OriginKey: w.EventKey, PreviousOwner: p.owner})
}
