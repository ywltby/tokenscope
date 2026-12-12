package history

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"

	"github.com/ywltby/tokenscope/internal/core/dedupe"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

// A previous scan can have seen a common streaming value before either
// session emitted its final usage. Split only when every stored origin and
// alias can be assigned from complete readings of that original copy.
type claudeForkMember struct {
	index                 int
	id                    int64
	anchor                bool
	message, origin, copy string
}

type claudeForkPlan struct {
	members  []claudeForkMember
	hold     map[int]bool
	obsolete []obsoleteClaudeCopy
}

func planClaudeChanges(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite) (claudeForkPlan, error) {
	p, err := planClaudeForks(ctx, q, writes)
	if err == nil {
		p.obsolete, err = obsoleteClaudeCopies(ctx, q, writes, p.hold)
	}
	return p, err
}

func (p claudeForkPlan) commit(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, s *WriteSummary) error {
	if len(p.members) == 0 && len(p.obsolete) == 0 {
		return nil
	}
	current, err := planClaudeChanges(ctx, q, writes)
	if err != nil {
		return err
	}
	if !slices.Equal(p.members, current.members) || !slices.Equal(p.obsolete, current.obsolete) || !maps.Equal(p.hold, current.hold) {
		return errNeedsCorrectionBackup
	}
	if err := retireClaudeCopies(ctx, q, p.obsolete); err != nil {
		return err
	}
	return p.apply(ctx, q, writes, s)
}

func planClaudeForks(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite) (claudeForkPlan, error) {
	var plan claudeForkPlan
	groups := make(map[int64][]int)
	var order []int64
	for i, w := range writes {
		if !nativeClaude(w) {
			continue
		}
		id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: "claude-message", Value: *w.SessionID + "|" + *w.RecordID})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return plan, err
		}
		if groups[id] == nil {
			order = append(order, id)
		}
		groups[id] = append(groups[id], i)
	}
	for _, id := range order {
		indexes := groups[id]
		links, err := q.CountClaudeLinks(ctx, id)
		if err != nil {
			return plan, err
		}
		if links.Messages < 2 {
			continue
		}
		stored, err := q.GetEvent(ctx, id)
		if err != nil {
			return plan, err
		}
		row := Row(stored)
		tokens, err := row.TokensParsed()
		if err != nil {
			return plan, err
		}
		prior, err := q.ListClaudeCopyAliases(ctx, id)
		if err != nil {
			return plan, err
		}
		w := writes[indexes[0]]
		if len(indexes) == 1 && sameClaudeObservation(row, w, tokens) && (claudeCopyValue(w) == "" || slices.Contains(prior, claudeCopyValue(w))) {
			continue
		}
		if len(indexes) == 1 && validClaudeCopy(w) {
			all, err := allClaudeMembersPresent(ctx, q, id, links.Messages, w)
			if err != nil {
				return plan, err
			}
			if all {
				continue
			}
		}
		var split []claudeForkMember
		if len(prior) == 1 && links.Messages == int64(len(indexes)) && links.Aliases == links.Messages+1 && links.Origins == links.Messages {
			for _, i := range indexes {
				member, ok, err := proveClaudeMember(ctx, q, row, writes[i], prior[0], i)
				if err != nil {
					return plan, err
				}
				if !ok {
					break
				}
				split = append(split, member)
			}
		}
		if len(split) == len(indexes) && slices.ContainsFunc(split, func(m claudeForkMember) bool { return m.anchor }) {
			plan.members = append(plan.members, split...)
		} else {
			if plan.hold == nil {
				plan.hold = make(map[int]bool)
			}
			for _, i := range indexes {
				plan.hold[i] = true
			}
		}
	}
	return plan, nil
}

// A shared stream can also advance as one. Every previous session must
// supply the same new terminal proof before replacing the common payload.
func allClaudeMembersPresent(ctx context.Context, q *sqlcgen.Queries, id, count int64, w EventWrite) (bool, error) {
	proof := claudeCopyValue(w)
	seen := make(map[string]bool)
	for i := -1; i < len(w.ClaudeObservations); i++ {
		v := w
		if i >= 0 {
			v = w.ClaudeObservations[i]
		}
		if claudeCopyValue(v) != proof || !validClaudeCopy(v) {
			continue
		}
		key := *v.SessionID + "|" + *v.RecordID
		if seen[key] {
			continue
		}
		owner, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: v.App.String(), Scheme: "claude-message", Value: key})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if owner == id {
			seen[key] = true
		}
	}
	return int64(len(seen)) == count, nil
}

func proveClaudeMember(ctx context.Context, q *sqlcgen.Queries, old Row, w EventWrite, proof string, index int) (claudeForkMember, bool, error) {
	var result claudeForkMember
	candidate, valid := claudeRead(w)
	if !valid || len(w.Origins) != 1 {
		return result, false, nil
	}
	tokens, err := old.TokensParsed()
	if err != nil {
		return result, false, err
	}
	for i := -1; i < len(w.ClaudeObservations); i++ {
		v := w
		if i >= 0 {
			v = w.ClaudeObservations[i]
		}
		if !sameText(v.SessionID, w.SessionID) || !sameClaudeObservation(old, v, tokens) || claudeCopyValue(v) != proof || !validClaudeCopy(v) {
			continue
		}
		prior, _ := claudeRead(v)
		if dedupe.ClaudeWins(prior, candidate) {
			continue
		}
		owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: v.EventKey})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return result, false, err
		}
		if owner == old.ID {
			return claudeForkMember{index: index, id: old.ID, anchor: old.EventKey == v.EventKey, message: *w.SessionID + "|" + *w.RecordID, origin: v.EventKey, copy: proof}, true, nil
		}
	}
	return result, false, nil
}

// Keep the original ID with the original source key. Transfer the other
// members' proven native links without recreating their provenance.
func (p claudeForkPlan) apply(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, summary *WriteSummary) error {
	for _, m := range p.members {
		w := writes[m.index]
		id := m.id
		if m.anchor {
			row, err := q.GetEvent(ctx, id)
			if err != nil {
				return err
			}
			if !rowContentEqual(Row(row), w) {
				payload := w
				payload.EventKey = row.EventKey
				if err := updateEvent(ctx, q, id, payload, ParserRevision); err != nil {
					return err
				}
				summary.Updated++
			}
		} else {
			var err error
			id, err = insertEvent(ctx, q, w)
			if err != nil {
				return err
			}
			summary.Inserted++
			summary.InsertedTokens = summary.InsertedTokens.AddCounts(w.Tokens)
			if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{PreviousOwner: m.id, Keeper: id, Kind: "native_file", OriginKey: m.origin}); err != nil {
				return err
			}
			for _, a := range w.Aliases {
				if a.Scheme == "claude-message" && a.Value == m.message || a.Scheme == "claude-copy" && a.Value == m.copy {
					if err := q.TransferAlias(ctx, sqlcgen.TransferAliasParams{PreviousOwner: m.id, Keeper: id, App: w.App.String(), Scheme: a.Scheme, Value: a.Value}); err != nil {
						return err
					}
				}
			}
		}
		if w.EventKey != m.origin {
			if _, err := addOrigin(ctx, q, id, w.Origins[0]); err != nil {
				return err
			}
		}
		if err := saveClaudeWinner(ctx, q, id, w.EventKey); err != nil {
			return err
		}
	}
	return nil
}
