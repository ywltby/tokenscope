package history

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/dedupe"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// A previous scan can have seen a common streaming value before either
// session emitted its final usage. Split only when every stored origin and
// alias can be assigned from complete readings of that original copy.
type claudeForkMember struct {
	index   int
	anchors []int64
	aliases []sqlcgen.TransferAliasParams
	origins []sqlcgen.TransferOriginParams
}

func sameForkMember(a, b claudeForkMember) bool {
	return a.index == b.index && slices.Equal(a.anchors, b.anchors) &&
		slices.Equal(a.aliases, b.aliases) && slices.Equal(a.origins, b.origins)
}

type claudeAliasUpgrade struct {
	alias        sqlcgen.UpgradeClaudeMessageAliasParams
	revoke       bool
	mergeFrom    int64
	uncertainKey string
}

type claudeForkPlan struct {
	pending  []claudeAliasUpgrade
	upgrades []claudeAliasUpgrade
	members  []claudeForkMember
	hold     map[int]bool
	obsolete []obsoleteClaudeCopy
}

func proxyAliasConflict(row Row, value string) bool {
	session, message, ok := decodeClaudeMessage(value)
	binding := ClaudeProxyBinding{SessionID: row.SessionID, RecordID: row.RecordID}
	return ok && binding.Conflicts(session, message)
}

func verifyStandaloneProxy(ctx context.Context, q *sqlcgen.Queries, row Row) error {
	links, err := q.CountClaudeLinks(ctx, row.ID)
	if err != nil {
		return err
	}
	owned, err := ownsCCSOrigin(ctx, q, row)
	if err != nil {
		return err
	}
	if !owned || links.Origins != 1 || links.Aliases != links.Messages {
		return errors.New("身份冲突：无法核实旧代理的消息别名归属")
	}
	return nil
}

func revokeProxyAlias(id int64, value string) claudeAliasUpgrade {
	return claudeAliasUpgrade{revoke: true, alias: sqlcgen.UpgradeClaudeMessageAliasParams{EventID: id, OldValue: value, NewValue: value}}
}

type proxyReview struct {
	checked map[int64]bool
	revoked []claudeAliasUpgrade
}

// Review the whole proxy even if only its valid donor survived on disk.
// An undecodable legacy spelling is not evidence of an identity conflict.
func (p *proxyReview) inspect(ctx context.Context, q *sqlcgen.Queries, row Row) error {
	if p.checked[row.ID] || !nonempty(row.SessionID) && !nonempty(row.RecordID) {
		return nil
	}
	p.checked[row.ID] = true
	values, err := q.ListClaudeProxyMessages(ctx, row.ID)
	if err != nil {
		return err
	}
	verified := false
	for _, value := range values {
		if !proxyAliasConflict(row, value) {
			continue
		}
		if !verified {
			if err := verifyStandaloneProxy(ctx, q, row); err != nil {
				return err
			}
			verified = true
		}
		p.revoked = append(p.revoked, revokeProxyAlias(row.ID, value))
	}
	return nil
}

// A copy's stored session is just its representative. Every member shares
// its record ID, so that exact suffix disambiguates the old alias.
func (p *proxyReview) legacyClaudeOwner(ctx context.Context, q *sqlcgen.Queries, v, terminal EventWrite, next EventAlias, old string) (claudeAliasUpgrade, error) {
	key := sqlcgen.FindEventByAliasParams{App: v.App.String(), Scheme: next.Scheme, Value: old}
	id, err := q.FindEventByAlias(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return claudeAliasUpgrade{}, nil
	}
	if err != nil {
		return claudeAliasUpgrade{}, err
	}
	row, err := q.GetEvent(ctx, id)
	if err != nil || row.App != key.App {
		return claudeAliasUpgrade{}, err
	}
	u := claudeAliasUpgrade{alias: sqlcgen.UpgradeClaudeMessageAliasParams{EventID: id, OldValue: old, NewValue: next.Value}}
	exact := old == next.Value
	switch row.OriginRank {
	case int64(NativeLog):
		if exact || !sameText(row.RecordID, v.RecordID) {
			return claudeAliasUpgrade{}, nil
		}
		links, err := q.CountClaudeLinks(ctx, id)
		if err != nil || links.Messages < 2 {
			return claudeAliasUpgrade{}, err
		}
	case int64(CcsImport):
		if !strings.HasPrefix(row.EventKey, "ccs|claude|proxy|") {
			return claudeAliasUpgrade{}, nil
		}
		if err := p.inspect(ctx, q, Row(row)); err != nil {
			return claudeAliasUpgrade{}, err
		}
		if exact {
			return claudeAliasUpgrade{}, nil
		}
		encoded, err := q.ListEncodedClaudeMessages(ctx, id)
		if err != nil {
			return claudeAliasUpgrade{}, err
		}
		value := restoredClaudeAlias(encoded, old)
		if value != "" {
			if proxyAliasConflict(Row(row), value) {
				return claudeAliasUpgrade{}, nil
			}
			u.alias.NewValue = value
			return u, nil
		}
		if ok, err := legacyProxyHit(ctx, q, Row(row), v); err != nil || !ok {
			return claudeAliasUpgrade{}, err
		}
		if !nonempty(row.SessionID) {
			// A canonical message already tied to another CCS proxy is
			// not a second candidate for this ambiguous old spelling.
			owner, err := claudeMessageProxy(ctx, q, next.Value)
			if err != nil || owner != "" && owner != row.EventKey {
				return claudeAliasUpgrade{}, err
			}
			if strings.Contains(*v.SessionID, "|") {
				u.uncertainKey = v.EventKey
				return u, nil
			}
		}
	default:
		return claudeAliasUpgrade{}, nil
	}
	key.Value = next.Value
	owner, err := q.FindEventByAlias(ctx, key)
	if errors.Is(err, sql.ErrNoRows) || err == nil && owner == id {
		return u, nil
	}
	if err != nil || row.OriginRank != int64(CcsImport) {
		return claudeAliasUpgrade{}, err
	}
	// A previous upgrade may already have inserted the native event.
	// Require a standalone proxy and an exact reread of the native owner.
	links, err := q.CountClaudeLinks(ctx, id)
	if err != nil || links.Aliases != 1 || links.Origins != 1 {
		return claudeAliasUpgrade{}, err
	}
	// The proxy can match an early streaming observation. The native
	// row must match the final reading of that same message.
	if sameText(v.SessionID, terminal.SessionID) && sameText(v.RecordID, terminal.RecordID) {
		if _, ok := claudeRead(terminal); !ok {
			return claudeAliasUpgrade{}, nil
		}
		v = terminal
	}
	native, err := q.GetEvent(ctx, owner)
	if err != nil || native.OriginRank != int64(NativeLog) || native.EventKey != v.EventKey || !rowContentEqual(Row(native), v) {
		return claudeAliasUpgrade{}, err
	}
	source, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: v.EventKey})
	if errors.Is(err, sql.ErrNoRows) {
		return claudeAliasUpgrade{}, nil
	}
	if err != nil || source != owner {
		return claudeAliasUpgrade{}, err
	}
	u.mergeFrom, u.alias.EventID = id, owner
	return u, nil
}

func decodeClaudeMessage(value string) (string, string, bool) {
	if session, message, plain := strings.Cut(value, "|"); plain {
		return session, message, session != "" && message != "" && !strings.Contains(message, "|")
	}
	left, right, ok := strings.Cut(strings.TrimPrefix(value, "v2:"), ":")
	if !ok || left == "" || right == "" {
		return "", "", false
	}
	session, err := hex.DecodeString(left)
	message, otherErr := hex.DecodeString(right)
	if err != nil || otherErr != nil ||
		model.IdentityPair(string(session), string(message)) != value {
		return "", "", false
	}
	return string(session), string(message), true
}

func restoredClaudeAlias(encoded []string, old string) string {
	var found string
	for _, value := range encoded {
		session, message, ok := decodeClaudeMessage(value)
		if !ok || session+"|"+message != old {
			continue
		}
		if found != "" {
			return ""
		}
		found = value
	}
	return found
}

func legacyClaudeMembers(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite) ([]claudeAliasUpgrade, map[int]bool, error) {
	type candidate struct {
		index   int
		upgrade claudeAliasUpgrade
	}
	var candidates []candidate
	review := proxyReview{checked: make(map[int64]bool)}
	seen := make(map[string]bool)
	claims := make(map[string]int)
	ambiguous := make(map[int]bool)
	for index, w := range writes {
		if !nativeClaude(w) {
			continue
		}
		for i := -1; i < len(w.ClaudeObservations); i++ {
			v := w
			if i >= 0 {
				v = w.ClaudeObservations[i]
			}
			if !nonempty(v.SessionID) || !sameText(v.RecordID, w.RecordID) {
				continue
			}
			next := EventAlias{App: w.App, Scheme: "claude-message", Value: model.IdentityPair(*v.SessionID, *v.RecordID)}
			if seen[next.Value] || !slices.Contains(w.Aliases, next) {
				continue
			}
			if _, ok := claudeRead(v); !ok {
				continue
			}
			old := *v.SessionID + "|" + *v.RecordID
			if next.Value == old {
				seen[next.Value] = true
			}
			u, err := review.legacyClaudeOwner(ctx, q, v, w, next, next.Value)
			if err == nil && u.alias.EventID == 0 && old != next.Value {
				u, err = review.legacyClaudeOwner(ctx, q, v, w, next, old)
			}
			if err != nil {
				return nil, nil, err
			}
			if u.alias.EventID == 0 {
				continue
			}
			seen[next.Value] = true
			// Two different tuples can both match a donated alias. Do
			// not let batch order select the proxy's owner.
			claim := u.alias.OldValue
			if prior, found := claims[claim]; found {
				if candidates[prior].upgrade != u {
					ambiguous[candidates[prior].index], ambiguous[index] = true, true
				}
				continue
			}
			claims[claim] = len(candidates)
			candidates = append(candidates, candidate{index, u})
		}
	}
	upgrades := review.revoked
	for _, c := range candidates {
		if !ambiguous[c.index] {
			upgrades = append(upgrades, c.upgrade)
		}
	}
	return upgrades, ambiguous, nil
}

func (p claudeForkPlan) upgradeMessages(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, summary *WriteSummary) error {
	current, ambiguous, err := legacyClaudeMembers(ctx, q, writes)
	if err != nil {
		return err
	}
	current = slices.DeleteFunc(current, func(u claudeAliasUpgrade) bool { return u.uncertainKey != "" })
	if len(ambiguous) != 0 || !slices.Equal(current, p.upgrades) {
		return errNeedsCorrectionBackup
	}
	for _, u := range current {
		if err := u.apply(ctx, q, summary); err != nil {
			return err
		}
	}
	return nil
}

func (u claudeAliasUpgrade) apply(ctx context.Context, q *sqlcgen.Queries, summary *WriteSummary) error {
	owner := u.alias.EventID
	if u.mergeFrom != 0 {
		owner = u.mergeFrom
		loser, err := q.GetEvent(ctx, u.mergeFrom)
		if err != nil {
			return err
		}
		removed, err := Row(loser).TokensParsed()
		if err != nil {
			return err
		}
		if err := mergeFacts(ctx, q, u.alias.EventID, []Row{Row(loser)}); err != nil {
			return err
		}
		// A separate terminal can win the merge before the normal writer
		// sees this proxy. Retain its verified original under the keeper.
		if loser.OriginRank == int64(CcsImport) && strings.HasPrefix(loser.EventKey, "ccs|claude|proxy|") {
			raw := Row(loser)
			raw.ID = u.alias.EventID
			if err := rememberProxy(ctx, q, raw); err != nil {
				return err
			}
		}
		summary.Merged++
		summary.RemovedTokens = summary.RemovedTokens.AddCounts(removed)
		if u.alias.OldValue == "" {
			// The keeper already owns the canonical spelling.
			return q.DeleteMeta(ctx, pendingProxyKey(owner))
		}
	}
	// Retain the original generation even if the same owner already
	// has both spellings after a previous collector's partial upgrade.
	var n int64
	var err error
	if u.revoke {
		n, err = q.RemoveClaudeMessageAlias(ctx, sqlcgen.RemoveClaudeMessageAliasParams{EventID: owner, IdentityValue: u.alias.NewValue})
	} else {
		n, err = q.UpgradeClaudeMessageAlias(ctx, u.alias)
	}
	if err != nil {
		return err
	}
	if n != 1 {
		return errNeedsCorrectionBackup
	}
	return q.DeleteMeta(ctx, pendingProxyKey(owner))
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

func (p *claudeForkPlan) keepOld(indexes []int) {
	if p.hold == nil {
		p.hold = make(map[int]bool)
	}
	for _, i := range indexes {
		p.hold[i] = true
	}
}

// Two old facts are connected if their messages now share a terminal,
// or if a terminal claims a copy key the other fact is leaving behind.
// A key links facts for verification only. It cannot prove that a new
// session was a member of the old group.
func claudeForkLinks(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, owners []claudeMessageOwner) (map[int][]int, error) {
	// All members of a proven copy share the same message ID. Limit
	// alias reads to messages that actually split in this batch.
	message := func(old claudeMessageOwner) string { return *writes[old.indexes[0]].RecordID }
	split := make(map[string]bool)
	for _, old := range owners {
		if len(old.indexes) > 1 {
			split[message(old)] = true
		}
	}
	links := make(map[int][]int)
	connect := func(a, b int) {
		if a != b {
			links[a] = append(links[a], b)
			links[b] = append(links[b], a)
		}
	}
	first := make(map[int]int)
	previous := make(map[string]int)
	for n, old := range owners {
		if !split[message(old)] {
			continue
		}
		proofs, err := q.ListClaudeCopyAliases(ctx, old.id)
		if err != nil {
			return nil, err
		}
		for _, proof := range proofs {
			previous[proof] = n
		}
		for _, i := range old.indexes {
			if other, ok := first[i]; ok {
				connect(n, other)
			} else {
				first[i] = n
			}
		}
	}
	for i, w := range writes {
		if n, ok := first[i]; ok {
			if other, found := previous[claudeCopyValue(w)]; found {
				connect(n, other)
			}
		}
	}
	return links, nil
}

func planClaudeForks(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, owners []claudeMessageOwner) (claudeForkPlan, error) {
	var plan claudeForkPlan
	var links map[int][]int
	visited := make(map[int]bool)
	for start, owner := range owners {
		if len(owner.indexes) < 2 || visited[start] {
			continue
		}
		if links == nil {
			var err error
			links, err = claudeForkLinks(ctx, q, writes, owners)
			if err != nil {
				return plan, err
			}
		}
		visited[start] = true
		component := []int{start}
		var indexes []int
		for n := 0; n < len(component); n++ {
			indexes = append(indexes, owners[component[n]].indexes...)
			for _, other := range links[component[n]] {
				if !visited[other] {
					visited[other] = true
					component = append(component, other)
				}
			}
		}
		slices.Sort(indexes)
		indexes = slices.Compact(indexes)
		members, drops, err := proveClaudeSplit(ctx, q, writes, indexes, owners, component)
		if err != nil {
			return plan, err
		}
		if len(members) == 0 {
			plan.keepOld(indexes)
			continue
		}
		plan.members = append(plan.members, members...)
		plan.obsolete = append(plan.obsolete, drops...)
	}

	for n, owner := range owners {
		if visited[n] {
			continue
		}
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
		if sameClaudeObservation(row, w, tokens) && (claudeCopyValue(w) == "" || slices.Contains(prior, claudeCopyValue(w))) {
			continue
		}
		if validClaudeCopy(w) {
			all, err := allClaudeMembersPresent(ctx, q, id, links.Messages, w)
			if err != nil {
				return plan, err
			}
			if all {
				continue
			}
		}
		plan.keepOld(indexes)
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
		key := model.IdentityPair(*v.SessionID, *v.RecordID)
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

type claudePrior struct {
	row                         Row
	tokens                      model.TokenCounts
	proof                       string
	links                       sqlcgen.CountClaudeLinksRow
	messages, origins           int64
	anchored, matched, retained bool
}

// Every old owner must be proved in full, even a single-session owner
// joining a split. A missing file or a foreign link (e.g. CCS) freezes
// just this connected set of requests.
func proveClaudeSplit(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, indexes []int, owners []claudeMessageOwner, component []int) ([]claudeForkMember, []obsoleteClaudeCopy, error) {
	old := make(map[int64]*claudePrior, len(component))
	for _, n := range component {
		id := owners[n].id
		stored, err := q.GetEvent(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		links, err := q.CountClaudeLinks(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		proofs, err := q.ListClaudeCopyAliases(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		if stored.OriginRank != int64(NativeLog) || links.Messages == 0 || len(proofs) > 1 ||
			links.Messages > 1 && len(proofs) != 1 || links.Aliases != links.Messages+int64(len(proofs)) {
			return nil, nil, nil
		}
		tokens, err := Row(stored).TokensParsed()
		if err != nil {
			return nil, nil, err
		}
		prior := &claudePrior{row: Row(stored), tokens: tokens, links: links}
		if len(proofs) == 1 {
			prior.proof = proofs[0]
		}
		old[id] = prior
	}

	var split []claudeForkMember
	assigned := make(map[string]bool)
	claimedOrigins := make(map[string]bool)
	for _, index := range indexes {
		group := claudeForkMember{index: index}
		ok, err := group.prove(ctx, q, writes[index], old, assigned, claimedOrigins)
		if !ok || err != nil {
			return nil, nil, err
		}
		split = append(split, group)
	}
	var drops []obsoleteClaudeCopy
	for _, n := range component {
		p := old[owners[n].id]
		if !p.anchored || !p.matched || p.messages != p.links.Messages || p.origins != p.links.Origins {
			return nil, nil, nil
		}
		if p.proof != "" && !p.retained {
			drops = append(drops, obsoleteClaudeCopy{p.row.ID, p.proof})
		}
	}
	return split, drops, nil
}

// Reconstruct the terminal per session from real source positions. Bind
// each old origin to its own message owner, never just to any member of
// the component. The current representative may have changed.
func (group *claudeForkMember) prove(ctx context.Context, q *sqlcgen.Queries, w EventWrite, old map[int64]*claudePrior, assigned, claimedOrigins map[string]bool) (bool, error) {
	latest := make(map[string]EventWrite)
	reads := make(map[string]EventWrite)
	sources := make(map[string]int64)
	matched := make(map[string]bool)
	for i := -1; i < len(w.ClaudeObservations); i++ {
		v := w
		if i >= 0 {
			v = w.ClaudeObservations[i]
		}
		event, ok := claudeRead(v)
		if !ok || !sameText(v.RecordID, w.RecordID) {
			return false, nil
		}
		if previous, found := reads[v.EventKey]; found {
			if !sameClaudeRead(previous, v) {
				return false, nil
			}
			continue
		}
		reads[v.EventKey] = v
		key := model.IdentityPair(*v.SessionID, *v.RecordID)
		if best, exists := latest[key]; !exists || winsClaudeRead(event, best) {
			latest[key] = v
		}
		for _, origin := range claudeOriginKeys(event, v.EventKey) {
			owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: origin})
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return false, err
			}
			p := old[owner]
			if p == nil || claimedOrigins[origin] || !sameText(p.row.RecordID, v.RecordID) || sources[key] != 0 && sources[key] != owner {
				return false, nil
			}
			// Count every stored spelling once, including mixed upgrades.
			// A collision must never stand in for a missing source.
			claimedOrigins[origin] = true
			sources[key] = owner
			group.origins = append(group.origins, sqlcgen.TransferOriginParams{PreviousOwner: owner, Kind: "native_file", OriginKey: origin})
			p.origins++
			if p.row.EventKey == origin {
				p.anchored = true
				group.anchors = append(group.anchors, owner)
			}
			if sameClaudeObservation(p.row, v, p.tokens) && claudeCopyValue(v) == p.proof && (p.proof == "" || validClaudeCopy(v)) {
				matched[key] = true
				p.matched = p.matched || rowContentEqual(p.row, v)
			}
		}
	}
	for _, o := range w.Origins {
		if _, read := reads[o.Key]; !read || o.Kind != "native_file" || o.App != w.App {
			return false, nil
		}
	}
	for _, a := range w.Aliases {
		if a.App != w.App || (a.Scheme != "claude-message" && a.Scheme != "claude-copy") {
			return false, nil
		}
		owner, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: a.Scheme, Value: a.Value})
		newAlias := errors.Is(err, sql.ErrNoRows)
		if err != nil && !newAlias {
			return false, err
		}
		p := old[owner]
		if !newAlias {
			if p == nil {
				return false, nil
			}
			group.aliases = append(group.aliases, sqlcgen.TransferAliasParams{PreviousOwner: owner, App: w.App.String(), Scheme: a.Scheme, Value: a.Value})
		}
		if a.Scheme == "claude-copy" {
			if !validClaudeCopy(w) || a.Value != claudeCopyValue(w) {
				return false, nil
			}
			if !newAlias {
				if p.proof != a.Value || p.retained {
					return false, nil
				}
				p.retained = true
			}
			continue
		}
		terminal, ok := latest[a.Value]
		if !ok || assigned[a.Value] || !sameClaudeTerminal(w, terminal) || sources[a.Value] != owner {
			return false, nil
		}
		delete(latest, a.Value)
		assigned[a.Value] = true
		if !newAlias {
			if !matched[a.Value] {
				return false, nil
			}
			p.messages++
		}
	}
	slices.Sort(group.anchors)
	return len(latest) == 0 && len(group.origins) > 0, nil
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

// Each old ID stays with its original source key. If several keys now
// share a terminal, keep the oldest ID. Move all proven links to their
// destinations before retiring any surplus row.
func (p claudeForkPlan) apply(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, summary *WriteSummary) error {
	for _, m := range p.members {
		w := writes[m.index]
		var id int64
		if len(m.anchors) > 0 {
			id = m.anchors[0]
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
		}
		for _, origin := range m.origins {
			if origin.PreviousOwner != id {
				origin.Keeper = id
				if err := q.TransferOrigin(ctx, origin); err != nil {
					return err
				}
			}
		}
		for _, a := range m.aliases {
			if a.PreviousOwner != id {
				a.Keeper = id
				if err := q.TransferAlias(ctx, a); err != nil {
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
	for _, m := range p.members {
		if len(m.anchors) < 2 {
			continue
		}
		var losers []Row
		for _, id := range m.anchors[1:] {
			row, err := q.GetEvent(ctx, id)
			if err != nil {
				return err
			}
			losers = append(losers, Row(row))
		}
		if err := mergeFacts(ctx, q, m.anchors[0], losers); err != nil {
			return err
		}
		summary.Merged += uint64(len(losers))
	}
	return nil
}
