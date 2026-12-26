package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

const dshPrefix = "native|deepseek-harness|"

var errDSH = errors.New("DeepSeek Harness 观察与来源或槽位身份不一致")

type dshSlot struct {
	scheme, alias, session, record string
}
type dshZeroObservation struct {
	Rank    int    `json:"rank"`
	Seconds int64  `json:"ts_sec"`
	Nanos   int64  `json:"ts_nano"`
	Key     string `json:"event_key"`
}
type dshChanges struct {
	scheme string
	writes map[string]EventWrite
	zeros  map[string]dshZeroObservation
}

// Derive the event coordinates even when there is no live fact. Reject
// non-canonical aliases before using them as history_meta keys.
func dshCoordinates(scheme, alias string) (dshSlot, error) {
	var parts []json.RawMessage
	var session string
	if json.Unmarshal([]byte(alias), &parts) != nil || len(parts) < 2 || json.Unmarshal(parts[0], &session) != nil {
		return dshSlot{}, errDSH
	}
	if scheme == "dsh-slot" {
		parts[0] = json.RawMessage(`"slot"`)
	} else {
		parts[0] = json.RawMessage(`"compact"`)
	}
	record, _ := json.Marshal(parts)
	e := model.UsageEvent{Agent: model.DeepSeekHarness, SessionID: session, RecordID: string(record)}
	if s, v, ok := e.NativeIdentity(); !ok || s != scheme || v != alias {
		return dshSlot{}, errDSH
	}
	return dshSlot{scheme, alias, session, string(record)}, nil
}

func dshRank(scheme, file, key string) int {
	prefix, rest, ok := strings.Cut(strings.TrimPrefix(key, dshPrefix), "|")
	if !ok || !strings.HasPrefix(key, dshPrefix) || file == "" {
		return 0
	}
	leading, digest, ok := observationSplitLast(rest)
	source, line, lineOK := observationSplitLast(leading)
	if !ok || !lineOK || file != source || !observationUnsigned(line) || !observationHexDigest(digest) {
		return 0
	}
	switch {
	case scheme == "dsh-slot" && prefix == "att":
		return 1
	case scheme == "dsh-slot" && prefix == "msg", scheme == "dsh-compaction" && prefix == "cmp":
		return 2
	}
	return 0
}

func validateDSHWrite(w EventWrite) error {
	if len(w.Aliases) != 1 || w.SessionID == nil || w.RecordID == nil || w.SourceFile == "" || w.TS.Unix() < 0 {
		return errDSH
	}
	a := w.Aliases[0]
	e := model.UsageEvent{Agent: w.App, SessionID: *w.SessionID, RecordID: *w.RecordID}
	if s, v, ok := e.NativeIdentity(); !ok || s != a.Scheme || v != a.Value || dshRank(s, w.SourceFile, w.EventKey) == 0 {
		return errDSH
	}
	for _, o := range w.Origins {
		if o.Kind != "native_file" || o.Key != w.EventKey {
			return errDSH
		}
	}
	return nil
}

func applyDSHObservations(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, retractions []EventRetraction, gen uint64, summary *WriteSummary) (bool, error) {
	groups := map[string]*dshChanges{}
	group := func(scheme, alias string) *dshChanges {
		if groups[alias] == nil {
			groups[alias] = &dshChanges{scheme, map[string]EventWrite{}, map[string]dshZeroObservation{}}
		}
		return groups[alias]
	}
	for _, w := range writes {
		if w.Precedence != NativeLog || w.Tokens.Input|w.Tokens.Output|w.Tokens.CacheRead|w.Tokens.CacheWrite == 0 {
			return false, errDSH
		}
		g := group(w.Aliases[0].Scheme, w.Aliases[0].Value)
		if old, ok := g.writes[w.SourceFile]; ok && !sameObservationWrite(old, w) {
			return false, errDSH
		}
		g.writes[w.SourceFile] = w
	}
	for _, z := range retractions {
		if z.Rank < 1 || z.Rank != dshRank(z.Scheme, z.SourceFile, z.EventKey) || z.TS.Unix() < 0 {
			return false, errDSH
		}
		if _, err := dshCoordinates(z.Scheme, z.StrongID); err != nil {
			return false, err
		}
		g := group(z.Scheme, z.StrongID)
		if _, ok := g.writes[z.SourceFile]; ok {
			return false, errDSH
		}
		zero := dshZeroObservation{z.Rank, z.TS.Unix(), int64(z.TS.Nanosecond()), z.EventKey}
		if prior, ok := g.zeros[z.SourceFile]; ok && prior != zero {
			return false, errDSH
		}
		g.zeros[z.SourceFile] = zero
	}
	changed := false
	for _, alias := range observationKeys(groups) {
		g := groups[alias]
		slot, err := dshCoordinates(g.scheme, alias)
		if err != nil {
			return false, err
		}
		updated, err := slot.commit(ctx, q, g, gen, summary)
		if err != nil {
			return false, err
		}
		changed = changed || updated
	}
	return changed, nil
}

func readDSHMap[T any](ctx context.Context, q *sqlcgen.Queries, key string) (map[string]T, error) {
	data, err := q.GetMeta(ctx, key)
	m := make(map[string]T)
	if errors.Is(err, sql.ErrNoRows) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal([]byte(data), &m) != nil || m == nil {
		return nil, errDSH
	}
	return m, nil
}
func writeDSHMap[T any](ctx context.Context, q *sqlcgen.Queries, key string, m map[string]T) error {
	if len(m) == 0 {
		return q.DeleteMeta(ctx, key)
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: key, Value: string(data)})
}
func dshRow(w EventWrite) sqlcgen.EventFileObservation {
	p := eventParams(0, w, ParserRevision)
	return sqlcgen.EventFileObservation{App: p.App, SourceFile: w.SourceFile, EventKey: p.EventKey, TsSeconds: p.TsSeconds, TsNanos: p.TsNanos,
		ReasoningEffort: p.ReasoningEffort,
		ModelRaw:        p.ModelRaw, ModelIdentity: p.ModelIdentity, ProjectKey: p.ProjectKey, SessionInitialCwd: p.SessionInitialCwd, EventCwd: p.EventCwd,
		InputTokens: p.InputTokens, OutputTokens: p.OutputTokens, CacheWriteTokens: p.CacheWriteTokens, CacheReadTokens: p.CacheReadTokens,
		CacheWrite5m: p.CacheWrite5m, CacheWrite1h: p.CacheWrite1h, ParserRevision: p.ParserRevision}
}

type dshPositives map[string]sqlcgen.EventFileObservation
type dshZeros map[string]dshZeroObservation

func (s dshSlot) selectWinner(p dshPositives, z dshZeros) (model.DSHOrder, error) {
	var best model.DSHOrder
	for file, row := range p {
		rank := dshRank(s.scheme, file, row.EventKey)
		if row.App != model.DeepSeekHarness.String() || file != row.SourceFile || rank == 0 || row.TsSeconds < 0 || row.TsNanos < 0 || row.TsNanos >= 1e9 || row.ModelRaw == "" || row.ModelIdentity == "" {
			return best, errDSH
		}
		if _, ok := z[file]; ok {
			return best, errDSH
		}
		t, err := parseRowTokens(row.InputTokens, row.OutputTokens, row.CacheWriteTokens, row.CacheReadTokens, row.CacheWrite5m, row.CacheWrite1h)
		if err != nil || t.Input|t.Output|t.CacheWrite|t.CacheRead == 0 {
			return best, errDSH
		}
		order := model.DSHOrder{Rank: rank, TS: time.Unix(row.TsSeconds, row.TsNanos).UTC(), Key: row.EventKey, Tokens: t}
		if order.Compare(best) > 0 {
			best = order
		}
	}
	for file, row := range z {
		if row.Rank < 1 || row.Rank != dshRank(s.scheme, file, row.Key) || row.Seconds < 0 || row.Nanos < 0 || row.Nanos >= 1e9 {
			return best, errDSH
		}
		order := model.DSHOrder{Rank: row.Rank, TS: time.Unix(row.Seconds, row.Nanos).UTC(), Key: row.Key}
		if order.Compare(best) > 0 {
			best = order
		}
	}
	return best, nil
}

// The file map, the materialized event and its source registrations share
// one transaction. Cached or absent files do not contribute replacements.
func (s dshSlot) commit(ctx context.Context, q *sqlcgen.Queries, g *dshChanges, gen uint64, summary *WriteSummary) (bool, error) {
	app := model.DeepSeekHarness.String()
	id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: app, Scheme: s.scheme, Value: s.alias})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	const pPrefix = "dsh_positive_obs:"
	const zPrefix = "dsh_zero_obs:"
	p, err := readDSHMap[sqlcgen.EventFileObservation](ctx, q, pPrefix+s.alias)
	if err != nil {
		return false, err
	}
	z, err := readDSHMap[dshZeroObservation](ctx, q, zPrefix+s.alias)
	if err != nil {
		return false, err
	}
	var prior Row
	if id != 0 {
		if len(p) > 0 {
			return false, errDSH
		}
		existing, err := q.GetEvent(ctx, id)
		if err != nil {
			return false, err
		}
		prior = Row(existing)
		if prior.App != app || !sameText(prior.SessionID, &s.session) || !sameText(prior.RecordID, &s.record) {
			return false, errDSH
		}
		if _, err := prior.TokensParsed(); err != nil {
			return false, err
		}
		rows, err := q.ReadEventObservations(ctx, id)
		if err != nil {
			return false, err
		}
		for _, r := range rows {
			r.EventID = 0
			p[r.SourceFile] = r
		}
	}
	if _, err := s.selectWinner(p, z); err != nil {
		return false, err
	}
	hasPrior := id != 0 || len(p)+len(z) > 0
	for file, w := range g.writes {
		if w.DSHAddOnly && hasPrior {
			continue
		}
		delete(z, file)
		p[file] = dshRow(w)
	}
	for file, zero := range g.zeros {
		delete(p, file)
		z[file] = zero
	}
	winner, err := s.selectWinner(p, z)
	if err != nil {
		return false, err
	}
	if err := writeDSHMap(ctx, q, zPrefix+s.alias, z); err != nil {
		return false, err
	}
	if winner.Tokens == (model.TokenCounts{}) {
		if err := writeDSHMap(ctx, q, pPrefix+s.alias, p); err != nil {
			return false, err
		}
		if id == 0 {
			return false, nil
		}
		if err := preserveHighWater(ctx, q); err != nil {
			return false, err
		}
		for _, remove := range []func(context.Context, int64) error{q.RemoveEventObservations, q.RemoveEventAliases, q.RemoveEventOrigins, q.RemoveEvent} {
			if err := remove(ctx, id); err != nil {
				return false, err
			}
		}
		summary.Deleted++
		return true, nil
	}
	changed, err := s.materialize(ctx, q, prior, p, z, winner, gen, summary)
	if err != nil {
		return false, err
	}
	if id == 0 {
		err = q.DeleteMeta(ctx, pPrefix+s.alias)
	}
	return changed, err
}

func (s dshSlot) materialize(ctx context.Context, q *sqlcgen.Queries, prior Row, p dshPositives, z dshZeros, winner model.DSHOrder, gen uint64, summary *WriteSummary) (bool, error) {
	var best sqlcgen.EventFileObservation
	for _, r := range p {
		if r.EventKey == winner.Key {
			best = r
			break
		}
	}
	w := EventWrite{App: model.DeepSeekHarness, EventKey: winner.Key, TS: winner.TS, ObservedAt: winner.TS, Tokens: winner.Tokens, Precedence: NativeLog,
		RequestSettings: model.RequestSettings{ReasoningEffort: best.ReasoningEffort},
		SessionID:       &s.session, RecordID: &s.record, ModelRaw: best.ModelRaw, ModelIdentity: best.ModelIdentity,
		ProjectKey: best.ProjectKey, SessionInitialCWD: best.SessionInitialCwd, EventCWD: best.EventCwd}
	changed := false
	id := prior.ID
	if id == 0 {
		var err error
		id, err = insertEvent(ctx, q, w)
		if err != nil {
			return false, err
		}
		n, err := q.AddAlias(ctx, sqlcgen.AddAliasParams{App: best.App, Scheme: s.scheme, Value: s.alias, EventID: id, CreatedGeneration: int64(gen)})
		if err != nil {
			return false, err
		}
		if n != 1 {
			return false, errDSH
		}
		summary.AliasesAdded++
		summary.Inserted++
		summary.InsertedTokens = summary.InsertedTokens.AddCounts(w.Tokens)
		changed = true
	} else if prior.EventKey != w.EventKey || !rowContentEqual(prior, w) || prior.ParserRevision != best.ParserRevision || prior.ReasoningEffort != best.ReasoningEffort {
		if err := updateEvent(ctx, q, id, w, best.ParserRevision); err != nil {
			return false, err
		}
		summary.Updated++
		changed = true
	} else {
		summary.Unchanged++
	}
	for file := range z {
		if _, err := q.RemoveOneObservation(ctx, sqlcgen.RemoveOneObservationParams{EventID: id, SourceFile: file, App: best.App}); err != nil {
			return false, err
		}
	}
	for _, file := range observationKeys(p) {
		r := p[file]
		r.EventID = id
		if err := q.UpsertObservation(ctx, sqlcgen.UpsertObservationParams(r)); err != nil {
			return false, err
		}
		n, err := addOrigin(ctx, q, id, EventOrigin{Kind: "native_file", App: w.App, Key: r.EventKey, ParserRevision: r.ParserRevision})
		if err != nil {
			return false, err
		}
		if n == 0 {
			owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: r.EventKey})
			if err != nil {
				return false, err
			}
			if owner != id {
				return false, errDSH
			}
		}
		summary.OriginsAdded += uint64(n)
	}
	return changed, nil
}
