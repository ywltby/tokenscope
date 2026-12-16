package history

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

var errDeclaration = errors.New("身份冲突：无法核实声明消息的成功代理与原代理，请重导完整的原始 CCS 数据")

// Each original proxy has one plan. A complete snapshot can release several
// messages to different proxies and keep the remaining messages in place.
type claudeDeclaration struct {
	plain       EventWrite
	declared    []EventWrite
	before, raw Row
	targets     map[string]*declarationTarget
	messages    []string
	receipts    []sqlcgen.ClaudeCCSReceiptsRow
	remaining   sqlcgen.CountClaudeLinksRow
	covered     *EventWrite
	upgrades    []claudeAliasUpgrade
	copyAlias   string
	ccsNativeLinks
}

type declarationTarget struct {
	alias, stored string
	existing      *Row
	joined        bool
	sessionKeys   []string
}

func declaredMessage(w EventWrite) bool {
	return proxyReimportCandidate(w) && w.successfulProxy() && nonempty(w.RecordID) && nonempty(w.SessionID) &&
		w.EventKey == "ccs|claude|proxy|session:"+*w.RecordID && len(w.Aliases) == 1 &&
		w.Aliases[0] == (EventAlias{App: w.App, Scheme: "claude-message", Value: model.IdentityPair(*w.SessionID, *w.RecordID)})
}

// ClaudeDeclarationOwner identifies the proxy releasing this message.
// The old concatenation is only a lookup hint. A saved session fixes its
// split. An explicit different session means an unrelated tuple, even if
// the two spellings were identical before encoding.
func (s *ReadSnapshot) ClaudeDeclarationOwner(ctx context.Context, w EventWrite) (string, error) {
	if !declaredMessage(w) {
		return "", nil
	}
	q := s.q
	current, err := q.ClaudeMessageProxy(ctx, w.Aliases[0].Value)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if _, wire, ok := legacyPair(w); ok {
		old, err := q.ClaudeMessageProxy(ctx, wire)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if err == nil && old.OriginKey != w.EventKey {
			if !nonempty(old.SessionID) {
				return "", errDeclaration
			}
			if sameText(old.SessionID, w.SessionID) {
				if current.OriginKey != "" && current.OriginKey != w.EventKey && current.OriginKey != old.OriginKey {
					return "", errDeclaration
				}
				return old.OriginKey, nil
			}
		}
	}
	if current.OriginKey == w.EventKey {
		return "", nil
	}
	return current.OriginKey, nil
}

func (s *ReadSnapshot) prepareDeclarations(ctx context.Context, writes []EventWrite) (map[int]*claudeDeclaration, error) {
	var sources map[string]int
	outgoing := make(map[string][]EventAlias)
	groups := make(map[int][]int)
	for i, w := range writes {
		if c := w.PreviousProxy; c != nil && c.proxy.declaration != nil {
			outgoing[c.proxy.EventKey] = append(outgoing[c.proxy.EventKey], w.Aliases...)
		}
		owner, err := s.ClaudeDeclarationOwner(ctx, w)
		if err != nil {
			return nil, err
		}
		if owner == "" {
			continue
		}
		if sources == nil {
			sources = make(map[string]int)
			for j := range writes {
				v := &writes[j]
				if v.successfulProxy() {
					if _, duplicate := sources[v.EventKey]; duplicate {
						return nil, errDeclaration
					}
					sources[v.EventKey] = j
				}
			}
		}
		j, found := sources[owner]
		if !found {
			return nil, errDeclaration
		}
		groups[j] = append(groups[j], i)
	}
	plans := make(map[int]*claudeDeclaration)
	for j, indices := range groups {
		plain := writes[j]
		plain.declaration = nil
		declared := make([]EventWrite, len(indices))
		for n, i := range indices {
			declared[n] = writes[i]
			declared[n].declaration = nil
		}
		// Reproduce the whole pre-allocation set for the transaction.
		// Only the final aliases on plain are written back to the proxy.
		plain.Aliases = append(slices.Clip(plain.Aliases), outgoing[plain.EventKey]...)
		d, err := readDeclaration(ctx, s.q, plain, declared)
		if err != nil {
			return nil, err
		}
		plans[j] = d
		for _, i := range indices {
			if d.targets[writes[i].EventKey].existing == nil {
				plans[i] = d
			}
		}
	}
	return plans, nil
}

func readDeclaration(ctx context.Context, q *sqlcgen.Queries, plain EventWrite, declared []EventWrite) (*claudeDeclaration, error) {
	if !plain.successfulProxy() || nonempty(plain.RecordID) || plain.ProxySplit != nil || plain.PreviousProxy != nil {
		return nil, errDeclaration
	}
	id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "ccs_request", OriginKey: plain.EventKey})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errDeclaration
	}
	if err != nil {
		return nil, err
	}
	r, err := q.GetEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	d := &claudeDeclaration{plain: plain, declared: declared, before: Row(r), raw: simulateImportRow(id, plain.EventKey, plain),
		targets: make(map[string]*declarationTarget)}
	if hit, err := q.FindEventByKey(ctx, plain.EventKey); err == nil && hit != id {
		return nil, errDeclaration
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	d.messages, err = q.ListClaudeProxyMessages(ctx, id)
	if err != nil {
		return nil, err
	}
	links, err := q.CountClaudeLinks(ctx, id)
	if err != nil {
		return nil, err
	}
	owners, err := d.partition(ctx, q)
	if err != nil {
		return nil, err
	}
	d.remaining = links
	d.remaining.Messages = int64(len(owners) - len(d.targets))
	d.remaining.Aliases = d.remaining.Messages
	d.receipts, err = q.ClaudeCCSReceipts(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := d.verifyReceipts(ctx, q, owners); err != nil {
		return nil, err
	}
	if r.OriginRank == int64(NativeLog) {
		if err := d.verifyTerminal(ctx, q, links.Aliases != links.Messages); err != nil {
			return nil, err
		}
	}
	if d.copyAlias != "" {
		links.Aliases--
	}
	if links.Aliases != links.Messages || links.Origins != int64(len(d.receipts)+len(d.nativeKeys)) {
		return nil, errDeclaration
	}
	d.remaining.Origins -= int64(len(d.nativeKeys))
	for _, target := range d.targets {
		d.remaining.Origins -= int64(len(target.sessionKeys))
		if target.joined {
			d.remaining.Origins--
		}
	}
	return d, nil
}

// Match the complete old set against the messages kept and released by
// this snapshot. One spelling can prove only one tuple. An independent
// session receipt contains just the message ID, so it too must be unique.
func (d *claudeDeclaration) partition(ctx context.Context, q *sqlcgen.Queries) (map[string]*declarationTarget, error) {
	remaining := make(map[string]bool)
	for _, a := range d.plain.Aliases {
		if a.App == model.ClaudeCode && a.Scheme == "claude-message" {
			remaining[a.Value] = true
		}
	}
	for _, w := range d.declared {
		if !declaredMessage(w) || w.ProxySplit != nil || w.PreviousProxy != nil ||
			remaining[w.Aliases[0].Value] || d.targets[w.EventKey] != nil {
			return nil, errDeclaration
		}
		if err := d.verifyDonation(w); err != nil {
			return nil, err
		}
		target, err := d.destination(ctx, q, w)
		if err != nil {
			return nil, err
		}
		d.targets[w.EventKey] = target
	}
	owners := make(map[string]*declarationTarget)
	for _, stored := range d.messages {
		value := stored
		session, message, ok := decodeClaudeMessage(stored)
		if !ok {
			if !nonempty(d.before.SessionID) || !sameText(d.before.SessionID, d.plain.SessionID) {
				return nil, errDeclaration
			}
			session = *d.before.SessionID
			message, ok = strings.CutPrefix(stored, session+"|")
			if !ok || message == "" {
				return nil, errDeclaration
			}
			value = model.IdentityPair(session, message)
		}
		// Only a known session can prove that two different spellings
		// of this message name the same pair.
		_, seen := owners[message]
		if conflictingDonor(d.plain.SessionID, session) || (seen && !nonempty(d.plain.SessionID)) {
			return nil, errDeclaration
		}
		target := d.targets["ccs|claude|proxy|session:"+message]
		if target == nil {
			if !remaining[value] {
				return nil, errDeclaration
			}
		} else {
			if target.alias != value {
				return nil, errDeclaration
			}
			target.stored = stored
		}
		owners[message] = target
		if stored == value {
			continue
		}
		if target != nil && target.existing != nil {
			d.upgrades = append(d.upgrades, revokeProxyAlias(d.before.ID, stored))
			continue
		}
		if target == nil {
			// The ordinary merge of a retained session upgrades its spelling.
			id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: d.before.App, Scheme: "claude-message", Value: value})
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if id != 0 && id != d.before.ID {
				continue
			}
		}
		d.upgrades = append(d.upgrades, claudeAliasUpgrade{alias: sqlcgen.UpgradeClaudeMessageAliasParams{
			EventID: d.before.ID, OldValue: stored, NewValue: value,
		}})
	}
	for _, target := range d.targets {
		if target.stored == "" {
			return nil, errDeclaration
		}
	}
	return owners, nil
}

// Before old spellings were checked, the declared proxy could already
// have been inserted separately. Reuse it only with its own CCS origin,
// canonical alias and verified original payload.
func (d *claudeDeclaration) destination(ctx context.Context, q *sqlcgen.Queries, w EventWrite) (*declarationTarget, error) {
	target := &declarationTarget{alias: w.Aliases[0].Value}
	key, err := q.FindEventByKey(ctx, w.EventKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "ccs_request", OriginKey: w.EventKey})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if key != 0 && key != id {
		return nil, errDeclaration
	}
	if id == d.before.ID {
		target.joined = true
		return target, nil
	}
	if id == 0 {
		// Only an old spelling could leave the canonical alias on an
		// independent session. Reuse that fact via the regular writer.
		if strings.Contains(target.alias, "|") {
			return target, nil
		}
		owner, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: d.before.App, Scheme: "claude-message", Value: target.alias})
		if errors.Is(err, sql.ErrNoRows) || owner == d.before.ID {
			return target, nil
		}
		if err != nil {
			return nil, err
		}
		r, err := q.GetEvent(ctx, owner)
		if err != nil {
			return nil, err
		}
		row := Row(r)
		if ok, err := matchesDeclaredSession(ctx, q, row, w, &d.raw); err != nil {
			return nil, err
		} else if !ok || d.before.OriginRank != int64(CcsImport) {
			return nil, errDeclaration
		}
		target.existing = &row
		return target, nil
	}
	if id != key || d.before.OriginRank != int64(CcsImport) {
		return nil, errDeclaration
	}
	binding, err := q.ClaudeProxyAliasGeneration(ctx, sqlcgen.ClaudeProxyAliasGenerationParams{
		Value: target.alias, OriginKey: w.EventKey, Model: &w.ModelRaw,
	})
	if errors.Is(err, sql.ErrNoRows) || err == nil && binding.EventID != id {
		return nil, errDeclaration
	}
	if err != nil {
		return nil, err
	}
	r, err := q.GetEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	row := Row(r)
	if row.OriginRank == int64(NativeLog) && sameText(row.SessionID, w.SessionID) && sameText(row.RecordID, w.RecordID) {
		digest, err := q.GetMeta(ctx, proxyProofKey(id))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if digest != proxyDigest(simulateImportRow(id, w.EventKey, w)) {
			return nil, errDeclaration
		}
	} else if !row.MatchesCCSSource(w) {
		return nil, errDeclaration
	}
	target.existing = &row
	return target, nil
}

func (d *claudeDeclaration) verifyDonation(w EventWrite) error {
	// Both proxies could have matched an observation with missing cache
	// creation. Never substitute one proxy's cache bucket for the other's.
	evidence := w
	evidence.Tokens.CacheWrite = 0
	if w.CCSSession != nil {
		if !validCCSSession(w.CCSSession, w.Aliases[0]) {
			return errDeclaration
		}
		evidence = *w.CCSSession
	}
	if ok, err := legacyProxyMatches(d.raw, evidence); err != nil {
		return err
	} else if !ok {
		return errDeclaration
	}
	return nil
}

func (d *claudeDeclaration) verifyReceipts(ctx context.Context, q *sqlcgen.Queries, owners map[string]*declarationTarget) error {
	var original sqlcgen.ClaudeCCSReceiptsRow
	joined := make(map[string]sqlcgen.ClaudeCCSReceiptsRow)
	anchor := d.before.EventKey == d.plain.EventKey
	for _, o := range d.receipts {
		switch {
		case o.OriginKey == d.plain.EventKey:
			original = o
		case d.targets[o.OriginKey] != nil:
			joined[o.OriginKey] = o
		default:
			rest, ok := strings.CutPrefix(o.OriginKey, "ccs|claude|")
			source, message, split := strings.Cut(rest, "|session:")
			target, known := owners[message]
			if !ok || !split || !CCSSessionSource(source) || !known {
				return errDeclaration
			}
			if target != nil {
				target.sessionKeys = append(target.sessionKeys, o.OriginKey)
			}
			anchor = anchor || d.before.EventKey == o.OriginKey
		}
	}
	if !anchor && d.before.OriginRank != int64(NativeLog) || original.BatchID == 0 || !sameText(original.SourceModelRaw, &d.plain.ModelRaw) {
		return errDeclaration
	}
	for i := range d.declared {
		w := &d.declared[i]
		if d.targets[w.EventKey].joined {
			later := joined[w.EventKey]
			if later.BatchID <= original.BatchID || !sameText(later.SourceModelRaw, &w.ModelRaw) {
				return errDeclaration
			}
			if rowContentEqual(d.before, *w) {
				d.covered = w
			}
		}
	}
	if d.before.OriginRank == int64(CcsImport) {
		if rowContentEqual(d.before, d.plain) {
			return nil
		}
		if d.covered == nil {
			return errDeclaration
		}
	}
	// A terminal may already have replaced either payload. A digest for
	// the declared proxy cannot attest the other proxy's old cache usage.
	digest, err := q.GetMeta(ctx, proxyProofKey(d.before.ID))
	if err == nil && digest == proxyDigest(d.raw) {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Only an already joined pair can use this fallback. All four sums
	// must describe exactly one original insertion, before the second link.
	if len(joined) == 0 || original.RequestsInserted != 1 || original.RequestsUpdated != 0 ||
		original.NetInputTokens != d.raw.InputTokens || original.NetOutputTokens != d.raw.OutputTokens ||
		original.NetCacheWriteTokens != d.raw.CacheWriteTokens || original.NetCacheReadTokens != d.raw.CacheReadTokens {
		return errProxyPayload
	}
	return nil
}

func (d *claudeDeclaration) verifyTerminal(ctx context.Context, q *sqlcgen.Queries, hasExtraAlias bool) error {
	r := d.before
	if d.remaining.Messages != 0 || len(d.declared) != 1 || !sameText(r.SessionID, d.declared[0].SessionID) || !sameText(r.RecordID, d.declared[0].RecordID) {
		return errDeclaration
	}
	t, err := r.TokensParsed()
	if err != nil {
		return err
	}
	e := claudeUsage(time.Unix(r.TsSeconds, r.TsNanos), r.ModelRaw, r.SessionID, r.RecordID, t)
	_, winner, err := readClaudeWinner(ctx, q, r, e, EventWrite{})
	if err != nil {
		return err
	}
	if winner == "" {
		return errDeclaration
	}
	if hasExtraAlias {
		proofs, err := q.ListClaudeCopyAliases(ctx, r.ID)
		if err != nil {
			return err
		}
		if len(proofs) != 1 || !matchesClaudeCopy(e, proofs[0]) {
			return errDeclaration
		}
		d.copyAlias = proofs[0]
	}
	d.covered = &d.declared[0]
	d.winner = winner
	return visitNativeOrigins(ctx, q, r.ID, model.ClaudeCode, func(k string) bool {
		d.nativeKeys = append(d.nativeKeys, k)
		return true
	})
}

func (d *claudeDeclaration) project(w EventWrite, rows []Row) ([]Row, error) {
	if target := d.targets[w.EventKey]; target != nil && target.stored != target.alias && len(rows) == 0 {
		// A new declaration has no canonical hit until the old alias is upgraded.
		return nil, nil
	}
	if len(rows) == 0 || rows[0].ID != d.before.ID {
		return nil, errDeclaration
	}
	if w.EventKey != d.plain.EventKey {
		if len(rows) != 1 {
			return nil, errDeclaration
		}
		return nil, nil
	}
	rows[0] = d.raw
	return rows, nil
}

// Install the declared event before normal writes so both row orders see
// the same released proxy. Existing origins keep their original audit IDs.
func (d *claudeDeclaration) apply(ctx context.Context, q *sqlcgen.Queries, runID int64, s *WriteSummary) error {
	check, err := readDeclaration(ctx, q, d.plain, d.declared)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(check, d) {
		return errDeclaration
	}
	for _, u := range d.upgrades {
		if err := u.apply(ctx, q, s); err != nil {
			return err
		}
	}
	if err := updateEventRow(ctx, q, d.raw); err != nil {
		return err
	}
	if err := q.DeleteMeta(ctx, proxyProofKey(d.before.ID)); err != nil {
		return err
	}
	for _, w := range d.declared {
		if err := d.applyTarget(ctx, q, runID, s, w); err != nil {
			return err
		}
	}
	return nil
}

func (d *claudeDeclaration) applyTarget(ctx context.Context, q *sqlcgen.Queries, runID int64, s *WriteSummary, w EventWrite) error {
	from := d.before.ID
	target := d.targets[w.EventKey]
	if target.existing != nil {
		return transferDeclarationOrigins(ctx, q, from, target.existing.ID, target.sessionKeys)
	}
	to, err := insertEvent(ctx, q, w)
	if err != nil {
		return err
	}
	transfer := func(scheme, value string) error {
		return q.TransferAlias(ctx, sqlcgen.TransferAliasParams{Keeper: to, PreviousOwner: from, App: d.before.App, Scheme: scheme, Value: value})
	}
	if err := transfer("claude-message", target.alias); err != nil {
		return err
	}
	if d.copyAlias != "" {
		if err := transfer("claude-copy", d.copyAlias); err != nil {
			return err
		}
	}
	keys := target.sessionKeys
	if target.joined {
		keys = append(slices.Clone(keys), w.EventKey)
	} else {
		o := w.Origins[0]
		o.ImportRunID = &runID
		n, err := addOrigin(ctx, q, to, o)
		if err != nil {
			return err
		}
		if n != 1 {
			return errDeclaration
		}
		s.OriginsAdded++
	}
	if err := transferDeclarationOrigins(ctx, q, from, to, keys); err != nil {
		return err
	}
	if _, err := rememberDeclaredProxy(ctx, q, to, w); err != nil {
		return err
	}
	if len(d.nativeKeys) != 0 {
		if err := q.DeleteMeta(ctx, claudeWinnerKey(from)); err != nil {
			return err
		}
		if err := d.transfer(ctx, q, from, to); err != nil {
			return err
		}
		terminal := d.before
		terminal.ID, terminal.EventKey = to, w.EventKey
		if err := updateEventRow(ctx, q, terminal); err != nil {
			return err
		}
	}
	s.Inserted++
	s.InsertedTokens = s.InsertedTokens.AddCounts(w.Tokens)
	return nil
}

func transferDeclarationOrigins(ctx context.Context, q *sqlcgen.Queries, from, to int64, keys []string) error {
	for _, key := range keys {
		if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{Keeper: to, PreviousOwner: from, Kind: "ccs_request", OriginKey: key}); err != nil {
			return err
		}
	}
	return nil
}
