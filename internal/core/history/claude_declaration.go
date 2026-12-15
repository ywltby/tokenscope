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

// A self-declared message can be present without a session row. Reserve it
// before classifying either proxy, even if the old proxy occurs last.
type claudeDeclaration struct {
	plain, declared EventWrite
	before, raw     Row
	alias           string
	joined, vacated bool
	sessionKeys     []string
	ccsNativeLinks
}

func declaredMessage(w EventWrite) bool {
	return proxyReimportCandidate(w) && w.successfulProxy() && nonempty(w.RecordID) && nonempty(w.SessionID) &&
		w.EventKey == "ccs|claude|proxy|session:"+*w.RecordID && len(w.Aliases) == 1 &&
		w.Aliases[0] == (EventAlias{App: w.App, Scheme: "claude-message", Value: model.IdentityPair(*w.SessionID, *w.RecordID)})
}

func prepareDeclarations(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite) (map[int]*claudeDeclaration, error) {
	var sources map[string]int
	var plans map[int]*claudeDeclaration
	for i := range writes {
		w := writes[i]
		if !declaredMessage(w) {
			continue
		}
		a := w.Aliases[0]
		owner, err := q.ClaudeMessageProxy(ctx, a.Value)
		if errors.Is(err, sql.ErrNoRows) || err == nil && owner.OriginKey == w.EventKey {
			continue
		}
		if err != nil {
			return nil, err
		}
		if sources == nil {
			sources = make(map[string]int)
			plans = make(map[int]*claudeDeclaration)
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
		j, found := sources[owner.OriginKey]
		if !found || plans[j] != nil || plans[i] != nil {
			return nil, errDeclaration
		}
		previous := writes[j]
		previous.declaration, w.declaration = nil, nil
		d, err := readDeclaration(ctx, q, previous, w)
		if err != nil {
			return nil, err
		}
		plans[j], plans[i] = d, d
	}
	return plans, nil
}

func readDeclaration(ctx context.Context, q *sqlcgen.Queries, plain, declared EventWrite) (*claudeDeclaration, error) {
	if !declaredMessage(declared) || !plain.successfulProxy() || nonempty(plain.RecordID) ||
		plain.ProxySplit != nil || declared.ProxySplit != nil || plain.PreviousProxy != nil || declared.PreviousProxy != nil {
		return nil, errDeclaration
	}
	a := declared.Aliases[0]
	if slices.Contains(plain.Aliases, a) {
		return nil, errDeclaration
	}
	binding, err := q.ClaudeProxyAliasGeneration(ctx, sqlcgen.ClaudeProxyAliasGenerationParams{
		Value: a.Value, OriginKey: plain.EventKey, Model: &plain.ModelRaw,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errDeclaration
	}
	if err != nil {
		return nil, err
	}
	id := binding.EventID
	r, err := q.GetEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	d := &claudeDeclaration{plain: plain, declared: declared, before: Row(r), raw: simulateImportRow(id, plain.EventKey, plain), alias: a.Value}
	// Both proxies could have matched an observation with missing cache
	// creation. Never substitute one proxy's cache bucket for the other's.
	evidence := declared
	evidence.Tokens.CacheWrite = 0
	if declared.CCSSession != nil {
		if !validCCSSession(declared.CCSSession, a) {
			return nil, errDeclaration
		}
		evidence = *declared.CCSSession
	}
	if ok, err := legacyProxyMatches(d.raw, evidence); err != nil {
		return nil, err
	} else if !ok {
		return nil, errDeclaration
	}
	for _, key := range []string{plain.EventKey, declared.EventKey} {
		if hit, err := q.FindEventByKey(ctx, key); err == nil && hit != id {
			return nil, errDeclaration
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if hit, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "ccs_request", OriginKey: declared.EventKey}); err == nil {
		if hit != id {
			return nil, errDeclaration
		}
		d.joined = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	messages, err := q.ListClaudeProxyMessages(ctx, id)
	if err != nil {
		return nil, err
	}
	links, err := q.CountClaudeLinks(ctx, id)
	if err != nil {
		return nil, err
	}
	if links.Aliases != int64(len(messages)) || !slices.Contains(messages, a.Value) {
		return nil, errDeclaration
	}
	d.vacated = len(messages) == 1
	for _, value := range messages {
		if value != a.Value && !slices.Contains(plain.Aliases, EventAlias{App: a.App, Scheme: a.Scheme, Value: value}) {
			return nil, errDeclaration
		}
	}
	receipts, err := q.ClaudeCCSReceipts(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := d.verifyReceipts(ctx, q, receipts); err != nil {
		return nil, err
	}
	if r.OriginRank == int64(NativeLog) {
		if err := d.verifyTerminal(ctx, q); err != nil {
			return nil, err
		}
	}
	if links.Origins != int64(len(receipts)+len(d.nativeKeys)) {
		return nil, errDeclaration
	}
	return d, nil
}

func (d *claudeDeclaration) verifyReceipts(ctx context.Context, q *sqlcgen.Queries, receipts []sqlcgen.ClaudeCCSReceiptsRow) error {
	var original, later sqlcgen.ClaudeCCSReceiptsRow
	anchor := d.before.EventKey == d.plain.EventKey
	for _, o := range receipts {
		switch o.OriginKey {
		case d.plain.EventKey:
			original = o
		case d.declared.EventKey:
			later = o
		default:
			rest, ok := strings.CutPrefix(o.OriginKey, "ccs|claude|")
			source, message, split := strings.Cut(rest, "|session:")
			if !ok || !split || !CCSSessionSource(source) || message != *d.declared.RecordID {
				return errDeclaration
			}
			d.sessionKeys = append(d.sessionKeys, o.OriginKey)
			anchor = anchor || d.before.EventKey == o.OriginKey
		}
	}
	if !anchor && d.before.OriginRank != int64(NativeLog) || original.BatchID == 0 ||
		d.joined && (later.BatchID <= original.BatchID || !sameText(later.SourceModelRaw, &d.declared.ModelRaw)) {
		return errDeclaration
	}
	if d.before.OriginRank == int64(CcsImport) {
		if rowContentEqual(d.before, d.plain) {
			return nil
		}
		if !d.joined || !rowContentEqual(d.before, d.declared) {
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
	if !d.joined || original.RequestsInserted != 1 || original.RequestsUpdated != 0 ||
		original.NetInputTokens != d.raw.InputTokens || original.NetOutputTokens != d.raw.OutputTokens ||
		original.NetCacheWriteTokens != d.raw.CacheWriteTokens || original.NetCacheReadTokens != d.raw.CacheReadTokens {
		return errProxyPayload
	}
	return nil
}

func (d *claudeDeclaration) verifyTerminal(ctx context.Context, q *sqlcgen.Queries) error {
	r := d.before
	if !d.vacated || !sameText(r.SessionID, d.declared.SessionID) || !sameText(r.RecordID, d.declared.RecordID) {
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
	d.winner = winner
	return visitNativeOrigins(ctx, q, r.ID, model.ClaudeCode, func(k string) bool {
		d.nativeKeys = append(d.nativeKeys, k)
		return true
	})
}

func (d *claudeDeclaration) project(w EventWrite, rows []Row) ([]Row, error) {
	if len(rows) == 0 || rows[0].ID != d.before.ID {
		return nil, errDeclaration
	}
	if w.EventKey == d.declared.EventKey {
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
	from := d.before.ID
	if err := updateEventRow(ctx, q, d.raw); err != nil {
		return err
	}
	to, err := insertEvent(ctx, q, d.declared)
	if err != nil {
		return err
	}
	if err := q.TransferAlias(ctx, sqlcgen.TransferAliasParams{Keeper: to, PreviousOwner: from, App: d.before.App, Scheme: "claude-message", Value: d.alias}); err != nil {
		return err
	}
	keys := d.sessionKeys
	if d.joined {
		keys = append(slices.Clone(keys), d.declared.EventKey)
	} else {
		o := d.declared.Origins[0]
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
	for _, key := range keys {
		if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{Keeper: to, PreviousOwner: from, Kind: "ccs_request", OriginKey: key}); err != nil {
			return err
		}
	}
	if _, err := rememberDeclaredProxy(ctx, q, to, d.declared); err != nil {
		return err
	}
	if err := q.DeleteMeta(ctx, proxyProofKey(from)); err != nil {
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
		terminal.ID, terminal.EventKey = to, d.declared.EventKey
		if err := updateEventRow(ctx, q, terminal); err != nil {
			return err
		}
	}
	s.Inserted++
	s.InsertedTokens = s.InsertedTokens.AddCounts(d.declared.Tokens)
	return nil
}
