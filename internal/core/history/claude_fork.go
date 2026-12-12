package history

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"

	"github.com/ywltby/tokenscope/internal/core/dedupe"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// A previous scan can have seen a common streaming value before either
// session emitted its final usage. Split only when every stored origin and
// alias can be assigned from complete readings of that original copy.
type claudeForkMember struct {
	index   int
	id      int64
	anchor  bool
	aliases []EventAlias
	origins []string
}

func sameForkMember(a, b claudeForkMember) bool {
	return a.index == b.index && a.id == b.id && a.anchor == b.anchor &&
		slices.Equal(a.aliases, b.aliases) && slices.Equal(a.origins, b.origins)
}

type claudeForkPlan struct {
	members  []claudeForkMember
	hold     map[int]bool
	obsolete []obsoleteClaudeCopy
}

func planClaudeChanges(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite) (claudeForkPlan, error) {
	owners, err := claudeMessageOwners(ctx, q, writes)
	if err != nil {
		return claudeForkPlan{}, err
	}
	p, err := planClaudeForks(ctx, q, writes, owners)
	if err != nil {
		return p, err
	}
	// Forks account for the original copy key as a group. A former
	// representative may have advanced while other members still use it.
	skip := p.hold
	if len(p.members) > 0 {
		skip = make(map[int]bool)
		maps.Copy(skip, p.hold)
		for _, m := range p.members {
			skip[m.index] = true
		}
	}
	drops, err := obsoleteClaudeCopies(ctx, q, writes, skip, owners)
	p.obsolete = append(p.obsolete, drops...)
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
	if !slices.EqualFunc(p.members, current.members, sameForkMember) || !slices.Equal(p.obsolete, current.obsolete) || !maps.Equal(p.hold, current.hold) {
		return errNeedsCorrectionBackup
	}
	if err := retireClaudeCopies(ctx, q, p.obsolete); err != nil {
		return err
	}
	return p.apply(ctx, q, writes, s)
}

// An old message owner may be a non-representative in today's batch.
// Resolve every terminal alias once, preserving write order for the
// transaction's second proof pass and for retiring superseded copy keys.
type claudeMessageOwner struct {
	id      int64
	indexes []int
}

func claudeMessageOwners(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite) ([]claudeMessageOwner, error) {
	groups := make(map[int64]int)
	var owners []claudeMessageOwner
	for i, w := range writes {
		if !nativeClaude(w) {
			continue
		}
		for _, alias := range w.Aliases {
			if alias.App != w.App || alias.Scheme != "claude-message" {
				continue
			}
			id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: alias.Scheme, Value: alias.Value})
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			n, found := groups[id]
			if !found {
				n = len(owners)
				groups[id] = n
				owners = append(owners, claudeMessageOwner{id: id})
			}
			group := &owners[n]
			if len(group.indexes) == 0 || group.indexes[len(group.indexes)-1] != i {
				group.indexes = append(group.indexes, i)
			}
		}
	}
	return owners, nil
}

func planClaudeForks(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, owners []claudeMessageOwner) (claudeForkPlan, error) {
	var plan claudeForkPlan
	for _, owner := range owners {
		id, indexes := owner.id, owner.indexes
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
		if len(indexes) > 1 && len(prior) == 1 && links.Aliases == links.Messages+1 && row.OriginRank == int64(NativeLog) {
			split, err = proveClaudeSplit(ctx, q, row, tokens, links, prior[0], writes, indexes)
			if err != nil {
				return plan, err
			}
		}
		if len(split) != 0 {
			plan.members = append(plan.members, split...)
			if !slices.ContainsFunc(split, func(m claudeForkMember) bool { return claudeCopyValue(writes[m.index]) == prior[0] }) {
				plan.obsolete = append(plan.obsolete, obsoleteClaudeCopy{id, prior[0]})
			}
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

// A split may leave several sessions sharing one terminal. Prove each
// destination from actual reads, then account for every durable message
// and origin, including all the earlier stream lines. Unknown provenance
// (including a CCS origin) leaves the entire original fact untouched.
func proveClaudeSplit(ctx context.Context, q *sqlcgen.Queries, old Row, tokens model.TokenCounts, links sqlcgen.CountClaudeLinksRow, proof string, writes []EventWrite, indexes []int) ([]claudeForkMember, error) {
	var split []claudeForkMember
	assigned := make(map[string]bool)
	var origins int64
	var anchor, matchedRow bool
	for _, index := range indexes {
		w := writes[index]
		if _, ok := claudeRead(w); !ok {
			return nil, nil
		}
		group := claudeForkMember{index: index, id: old.ID}
		latest := make(map[string]EventWrite)
		prior := make(map[string]bool)
		reads := make(map[string]EventWrite)
		for i := -1; i < len(w.ClaudeObservations); i++ {
			v := w
			if i >= 0 {
				v = w.ClaudeObservations[i]
			}
			event, ok := claudeRead(v)
			if !ok || !sameText(v.RecordID, old.RecordID) {
				return nil, nil
			}
			if previous, found := reads[v.EventKey]; found {
				if !sameClaudeRead(previous, v) {
					return nil, nil
				}
				continue
			}
			reads[v.EventKey] = v
			key := *v.SessionID + "|" + *v.RecordID
			best, exists := latest[key]
			if !exists || winsClaudeRead(event, best) {
				latest[key] = v
			}

			owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: v.EventKey})
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if owner != old.ID {
				return nil, nil
			}
			group.origins = append(group.origins, v.EventKey)
			origins++
			group.anchor = group.anchor || old.EventKey == v.EventKey
			if sameClaudeObservation(old, v, tokens) && claudeCopyValue(v) == proof && validClaudeCopy(v) {
				prior[key] = true
				matchedRow = matchedRow || rowContentEqual(old, v)
			}
		}
		for _, a := range w.Aliases {
			if a.App != w.App || (a.Scheme != "claude-message" && a.Scheme != "claude-copy") {
				return nil, nil
			}
			owner, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: a.Scheme, Value: a.Value})
			newAlias := errors.Is(err, sql.ErrNoRows)
			if err != nil && !newAlias {
				return nil, err
			}
			if !newAlias {
				if owner != old.ID {
					return nil, nil
				}
				group.aliases = append(group.aliases, a)
			}
			if a.Scheme == "claude-copy" {
				if !validClaudeCopy(w) || a.Value != claudeCopyValue(w) {
					return nil, nil
				}
				continue
			}
			terminal, ok := latest[a.Value]
			if !ok || assigned[a.Value] || !sameClaudeTerminal(w, terminal) {
				return nil, nil
			}
			delete(latest, a.Value)
			if !newAlias {
				if !prior[a.Value] {
					return nil, nil
				}
				assigned[a.Value] = true
			}
		}
		if len(latest) != 0 || len(group.origins) == 0 {
			return nil, nil
		}
		anchor = anchor || group.anchor
		split = append(split, group)
	}
	if !anchor || !matchedRow || int64(len(assigned)) != links.Messages || origins != links.Origins {
		return nil, nil
	}
	return split, nil
}

func winsClaudeRead(event model.UsageEvent, other EventWrite) bool {
	current, _ := claudeRead(other)
	return dedupe.ClaudeWins(event, current)
}

func sameClaudeTerminal(w, v EventWrite) bool {
	if sameText(w.SessionID, v.SessionID) {
		return w.EventKey == v.EventKey && sameClaudeRead(w, v)
	}
	return *w.SessionID < *v.SessionID && claudeCopyValue(w) == claudeCopyValue(v) && validClaudeCopy(w) && validClaudeCopy(v) &&
		slices.ContainsFunc(w.Origins, func(o EventOrigin) bool { return o.Kind == "native_file" && o.Key == v.EventKey })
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
			for _, origin := range m.origins {
				if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{PreviousOwner: m.id, Keeper: id, Kind: "native_file", OriginKey: origin}); err != nil {
					return err
				}
			}
			for _, a := range m.aliases {
				if err := q.TransferAlias(ctx, sqlcgen.TransferAliasParams{PreviousOwner: m.id, Keeper: id, App: w.App.String(), Scheme: a.Scheme, Value: a.Value}); err != nil {
					return err
				}
			}
		}
		for _, origin := range w.Origins {
			if origin.Kind == "native_file" && origin.Key == w.EventKey {
				if _, err := addOrigin(ctx, q, id, origin); err != nil {
					return err
				}
				break
			}
		}
		if err := saveClaudeWinner(ctx, q, id, w.EventKey); err != nil {
			return err
		}
	}
	return nil
}
