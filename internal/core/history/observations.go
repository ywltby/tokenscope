package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

const observationStepScheme = "antigravity-cli-step"

type observationChanges struct {
	writes      map[string]EventWrite
	retractions map[string]bool
}

type fileObservation struct {
	row    sqlcgen.EventFileObservation
	ts     time.Time
	tokens model.TokenCounts
}

func applyObservations(ctx context.Context, q *sqlcgen.Queries, writes []EventWrite, retractions []EventRetraction, generation uint64, summary *WriteSummary) (bool, error) {
	groups, err := groupObservations(writes, retractions)
	if err != nil {
		return false, err
	}
	changed := false
	agent := model.AntigravityCLI.String()
	for _, strong := range observationKeys(groups) {
		group := groups[strong]
		files := observationKeys(group.writes)
		var seed *EventWrite
		for _, file := range files {
			w := group.writes[file]
			if seed == nil || compareObservations(w.TS, w.Tokens, w.EventKey, seed.TS, seed.Tokens, seed.EventKey) >= 0 {
				copy := w
				seed = &copy
			}
		}
		id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{
			App: agent, Scheme: observationStepScheme, Value: strong,
		})
		inserted := false
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if seed == nil {
				continue
			}
			id, err = insertEvent(ctx, q, *seed)
			if err != nil {
				return false, err
			}
			aliasCount, err := q.AddAlias(ctx, sqlcgen.AddAliasParams{
				EventID: id, App: agent, Scheme: observationStepScheme,
				Value: strong, CreatedGeneration: int64(generation),
			})
			if err != nil {
				return false, err
			}
			if aliasCount != 1 {
				return false, errors.New("Antigravity CLI 强身份已指向另一历史事实")
			}
			summary.AliasesAdded++
			inserted = true
		case err != nil:
			return false, err
		}

		existing, err := q.GetEvent(ctx, id)
		if err != nil {
			return false, err
		}
		if existing.App != agent {
			return false, errors.New("Antigravity CLI 强身份没有对应应用的历史事实")
		}
		if _, err := Row(existing).TokensParsed(); err != nil {
			return false, err
		}
		if len(files) != 0 {
			oldRows, err := q.ReadEventObservations(ctx, id)
			if err != nil {
				return false, err
			}
			prior := make(map[string]sqlcgen.EventFileObservation, len(oldRows))
			for _, row := range oldRows {
				prior[row.SourceFile] = row
			}
			for _, file := range files {
				w := group.writes[file]
				if err := upsertFileObservation(ctx, q, id, w, prior[file]); err != nil {
					return false, err
				}
				for _, supplied := range w.Origins {
					// Native observation ownership persists no import metadata.
					o := EventOrigin{Kind: supplied.Kind, Key: supplied.Key, App: supplied.App, ParserRevision: supplied.ParserRevision}
					owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: o.Kind, OriginKey: o.Key})
					if err == nil && owner != id {
						return false, errors.New("Antigravity CLI 来源证据指向另一历史事实")
					}
					if err == nil {
						continue
					}
					if !errors.Is(err, sql.ErrNoRows) {
						return false, err
					}
					n, err := addOrigin(ctx, q, id, o)
					if err != nil {
						return false, err
					}
					summary.OriginsAdded += uint64(n)
				}
			}
		}
		var retracted int64
		for _, file := range observationKeys(group.retractions) {
			n, err := q.RemoveOneObservation(ctx, sqlcgen.RemoveOneObservationParams{EventID: id, SourceFile: file, App: agent})
			if err != nil {
				return false, err
			}
			retracted += n
		}
		if retracted == 0 && seed == nil {
			continue
		}

		rows, err := q.ReadEventObservations(ctx, id)
		if err != nil {
			return false, err
		}
		// Select usage, project coordinates and concrete model independently,
		// always ranking by the original observation rather than a backfill.
		var winner, projectWitness, modelWitness *fileObservation
		for _, row := range rows {
			if row.App != agent {
				continue
			}
			tokens, err := parseRowTokens(row.InputTokens, row.OutputTokens, row.CacheWriteTokens, row.CacheReadTokens, row.CacheWrite5m, row.CacheWrite1h)
			if err != nil {
				return false, err
			}
			obs := &fileObservation{
				row: row, ts: time.Unix(row.TsSeconds, row.TsNanos).UTC(), tokens: tokens,
			}
			if winner == nil || obs.compare(winner) >= 0 {
				winner = obs
			}
			if row.ProjectKey != nil && (projectWitness == nil || obs.compare(projectWitness) >= 0) {
				projectWitness = obs
			}
			if observationConcreteModel(row.ModelRaw, row.ModelIdentity) && (modelWitness == nil || obs.compare(modelWitness) >= 0) {
				modelWitness = obs
			}
		}
		if winner == nil {
			if err := preserveHighWater(ctx, q); err != nil {
				return false, err
			}
			if err := q.RemoveEventAliases(ctx, id); err != nil {
				return false, err
			}
			if err := q.RemoveEventOrigins(ctx, id); err != nil {
				return false, err
			}
			if err := q.RemoveEvent(ctx, id); err != nil {
				return false, err
			}
			summary.Deleted++
			changed = true
			continue
		}
		materialized := EventWrite{
			EventKey: winner.row.EventKey, App: model.AntigravityCLI, TS: winner.ts, ObservedAt: winner.ts,
			ModelRaw: model.UnknownModel, ModelIdentity: model.UnknownModel,
			SessionID: existing.SessionID, RecordID: existing.RecordID, ProjectKey: existing.ProjectKey,
			SessionInitialCWD: existing.SessionInitialCwd, EventCWD: existing.EventCwd,
			Tokens: winner.tokens, Precedence: NativeLog,
		}
		if projectWitness != nil {
			materialized.ProjectKey = projectWitness.row.ProjectKey
			materialized.SessionInitialCWD = projectWitness.row.SessionInitialCwd
			materialized.EventCWD = projectWitness.row.EventCwd
		}
		if modelWitness != nil {
			materialized.ModelRaw, materialized.ModelIdentity = modelWitness.row.ModelRaw, modelWitness.row.ModelIdentity
		} else if observationConcreteModel(existing.ModelRaw, existing.ModelIdentity) {
			materialized.ModelRaw, materialized.ModelIdentity = existing.ModelRaw, existing.ModelIdentity
		}
		materializedChanged := existing.EventKey != materialized.EventKey ||
			existing.ParserRevision != winner.row.ParserRevision || !rowContentEqual(Row(existing), materialized)
		if materializedChanged {
			if err := updateEvent(ctx, q, id, materialized, winner.row.ParserRevision); err != nil {
				return false, err
			}
		}
		switch {
		case inserted:
			summary.Inserted++
			summary.InsertedTokens = summary.InsertedTokens.AddCounts(materialized.Tokens)
		case materializedChanged:
			summary.Updated++
		case seed != nil:
			summary.Unchanged++
		}
		// As in v0.11.0, changing provenance metadata alone is not a query
		// generation change when the visible fact is identical.
		changed = changed || inserted || materializedChanged
	}
	return changed, nil
}

func observationKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func groupObservations(writes []EventWrite, retractions []EventRetraction) (map[string]*observationChanges, error) {
	groups := make(map[string]*observationChanges)
	group := func(key string) *observationChanges {
		if w := groups[key]; w != nil {
			return w
		}
		w := &observationChanges{writes: make(map[string]EventWrite), retractions: make(map[string]bool)}
		groups[key] = w
		return w
	}
	for _, w := range writes {
		strong, err := proveFileObservation(w)
		if err != nil {
			return nil, err
		}
		current := group(strong)
		if prev, ok := current.writes[w.SourceFile]; ok && !sameObservationWrite(prev, w) {
			return nil, errors.New("Antigravity CLI 观察同一文件含互相冲突的步骤终值")
		}
		current.writes[w.SourceFile] = w
	}
	for _, ret := range retractions {
		session, step, ok := observationSplitLast(ret.StrongID)
		if ret.SourceFile == "" || !ok || session == "" || !observationUnsigned(step) {
			return nil, errors.New("Antigravity CLI 退选缺少合法的强身份或来源文件")
		}
		current := group(ret.StrongID)
		if _, ok := current.writes[ret.SourceFile]; ok {
			return nil, errors.New("Antigravity CLI 同一文件的步骤不能同时写入与退选")
		}
		current.retractions[ret.SourceFile] = true
	}
	return groups, nil
}

func proveFileObservation(w EventWrite) (string, error) {
	t := w.Tokens
	if w.App != model.AntigravityCLI || w.Precedence != NativeLog || w.SessionID == nil || *w.SessionID == "" ||
		w.RecordID == nil || !observationUnsigned(*w.RecordID) || t.Input|t.Output|t.CacheRead|t.CacheWrite == 0 {
		return "", errors.New("Antigravity CLI 观察必须是带合法步骤和会话的非零原生日志")
	}
	if strings.TrimSpace(w.ModelRaw) == "" || w.ModelIdentity == "" ||
		(!isObservationASCII(w.ModelIdentity) && strings.TrimSpace(w.ModelIdentity) == "") {
		return "", errors.New("Antigravity CLI 观察缺少模型与身份字段")
	}
	input := model.UsageEvent{
		InputTokens: t.Input, OutputTokens: t.Output, CacheReadTokens: t.CacheRead, CacheWriteTokens: t.CacheWrite,
		CacheWrite5m: t.CacheWrite5m, CacheWrite1h: t.CacheWrite1h, CacheWriteSplitKnown: t.CacheWriteSplitKnown,
	}
	if err := input.ValidateBuckets(); err != nil {
		return "", err
	}
	strong := *w.SessionID + "|" + *w.RecordID
	if len(w.Aliases) != 1 || w.Aliases[0].App != w.App ||
		w.Aliases[0].Scheme != observationStepScheme || w.Aliases[0].Value != strong {
		return "", errors.New("Antigravity CLI 观察的强身份与步骤不一致")
	}
	native, ok := strings.CutPrefix(w.EventKey, "native|antigravity-cli|")
	leading, digest, digestOK := observationSplitLast(native)
	source, line, lineOK := observationSplitLast(leading)
	if !ok || !digestOK || !lineOK || source == "" || source != w.SourceFile ||
		!observationUnsigned(line) || !observationHexDigest(digest) {
		return "", errors.New("Antigravity CLI 观察的来源文件、行序或摘要无效")
	}
	for _, o := range w.Origins {
		if o.Kind != "native_file" || o.App != w.App || o.Key != w.EventKey {
			return "", errors.New("Antigravity CLI 来源证据不属于该次观察")
		}
	}
	return strong, nil
}

func observationSplitLast(s string) (left, right string, ok bool) {
	i := strings.LastIndexByte(s, '|')
	if i < 0 {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

func observationUnsigned(s string) bool {
	s = strings.TrimPrefix(s, "+") // Rust unsigned FromStr allows a leading +.
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil
}

func observationHexDigest(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func sameObservationWrite(a, b EventWrite) bool {
	if !a.TS.Equal(b.TS) || !a.ObservedAt.Equal(b.ObservedAt) {
		return false
	}
	a.TS, a.ObservedAt, b.TS, b.ObservedAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	if len(a.Origins) == 0 && len(b.Origins) == 0 {
		a.Origins, b.Origins = nil, nil
	}
	return reflect.DeepEqual(a, b)
}

func compareObservations(a time.Time, aTokens model.TokenCounts, aKey string, b time.Time, bTokens model.TokenCounts, bKey string) int {
	if n := a.Compare(b); n != 0 {
		return n
	}
	if n := aTokens.Total().Cmp(bTokens.Total()); n != 0 {
		return n
	}
	return strings.Compare(aKey, bKey)
}

func (a *fileObservation) compare(b *fileObservation) int {
	return compareObservations(a.ts, a.tokens, a.row.EventKey, b.ts, b.tokens, b.row.EventKey)
}

func upsertFileObservation(ctx context.Context, q *sqlcgen.Queries, id int64, w EventWrite, prior sqlcgen.EventFileObservation) error {
	raw, identity := w.ModelRaw, w.ModelIdentity
	if !observationConcreteModel(raw, identity) {
		raw, identity = model.UnknownModel, model.UnknownModel
		if observationConcreteModel(prior.ModelRaw, prior.ModelIdentity) {
			raw, identity = prior.ModelRaw, prior.ModelIdentity
		}
	}
	t := w.Tokens
	var short, long *string
	if t.CacheWriteSplitKnown {
		s, l := strconv.FormatUint(t.CacheWrite5m, 10), strconv.FormatUint(t.CacheWrite1h, 10)
		short, long = &s, &l
	}
	err := q.UpsertObservation(ctx, sqlcgen.UpsertObservationParams{
		EventID: id, App: w.App.String(), SourceFile: w.SourceFile, EventKey: w.EventKey,
		TsSeconds: w.TS.Unix(), TsNanos: int64(w.TS.Nanosecond()), ModelRaw: raw, ModelIdentity: identity,
		ProjectKey: w.ProjectKey, SessionInitialCwd: w.SessionInitialCWD, EventCwd: w.EventCWD,
		InputTokens: strconv.FormatUint(t.Input, 10), OutputTokens: strconv.FormatUint(t.Output, 10),
		CacheReadTokens: strconv.FormatUint(t.CacheRead, 10), CacheWriteTokens: strconv.FormatUint(t.CacheWrite, 10),
		CacheWrite5m: short, CacheWrite1h: long, ParserRevision: ParserRevision,
	})
	if err != nil {
		return fmt.Errorf("write Antigravity CLI observation: %w", err)
	}
	return nil
}

func isObservationASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// This is the v0.11.0 eligibility check for a concrete Antigravity model
// witness. It does not import or reinterpret an agent's stored session logs.
func observationConcreteModel(raw, identity string) bool {
	if strings.TrimSpace(identity) == "" {
		return false
	}
	lower := func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}
	missing := func(s string) bool {
		switch strings.Map(lower, s) {
		case "", "none", model.UnknownModel:
			return true
		}
		return false
	}
	raw = strings.TrimSpace(raw)
	if missing(raw) || strings.ContainsAny(raw, "<>") || strings.ContainsFunc(raw, unicode.IsControl) {
		return false
	}
	tokenBoundary := func(r rune) bool { return unicode.IsSpace(r) || r == '(' || r == ')' }
	id := strings.Join(strings.FieldsFunc(raw, tokenBoundary), "-")
	if missing(id) {
		return false
	}
	leaf := id[strings.LastIndexByte(id, '/')+1:]
	base, _, _ := strings.Cut(leaf, ":")
	base = strings.Trim(base, "-._") // only the non-empty predicate matters
	if len(base) == 0 {
		return false
	}
	switch strings.Map(lower, id) {
	case "orchestrator-carbon", "orchestrator-argon", "orchestrator-neon",
		"gemini-pro-orchestrator", "gemini-pro-orchestrator-argon", "gemini-pro-orchestrator-g1-pro",
		"gemini-pro-orchestrator-neon", "gemini-flash-worker-agy", "gemini-flash":
		return false
	}
	return true
}
