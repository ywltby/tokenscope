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

// Older collectors could attach two native positions to one fact. Keep the
// prior row even if no matching position survives. In that case we must not
// retry a full backup on every collection. Claude rejected conflicting
// positions, so its old aliases need lookup only.
type pairConflict struct {
	owner    int64
	winner   string
	reanchor bool
	alias    EventAlias
}

func collidedPair(ctx context.Context, q *sqlcgen.Queries, w EventWrite) (pairConflict, error) {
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
