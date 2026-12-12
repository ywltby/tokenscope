package history

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/dedupe"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

const claudePrefix = "native|claude-code|"

func claudeWinnerKey(id int64) string {
	return "claude_winner_key:" + strconv.FormatInt(id, 10)
}

func nativeClaude(w EventWrite) bool {
	return w.App == model.ClaudeCode && w.Precedence == NativeLog && nonempty(w.RecordID) && nonempty(w.SessionID) && strings.HasPrefix(w.EventKey, claudePrefix)
}

// Decode from the right. A decimal line number cannot be compared as part
// of a string, and the source path can itself contain a delimiter.
func claudePosition(key string) (string, uint64, bool) {
	raw, ok := strings.CutPrefix(key, claudePrefix)
	end := strings.LastIndexByte(raw, '|')
	if !ok || end <= 0 || len(raw)-end != 17 {
		return "", 0, false
	}
	split := strings.LastIndexByte(raw[:end], '|')
	if split <= 0 {
		return "", 0, false
	}
	line, err := strconv.ParseUint(raw[split+1:end], 10, 64)
	return raw[:split], line, err == nil
}

func claudeUsage(ts time.Time, modelRaw string, session, record *string, t model.TokenCounts) model.UsageEvent {
	return model.UsageEvent{Agent: model.ClaudeCode, TS: ts.UTC(), Model: modelRaw, SessionID: *session, RecordID: *record,
		InputTokens: t.Input, OutputTokens: t.Output, CacheWriteTokens: t.CacheWrite, CacheReadTokens: t.CacheRead,
		CacheWrite5m: t.CacheWrite5m, CacheWrite1h: t.CacheWrite1h, CacheWriteSplitKnown: t.CacheWriteSplitKnown}
}

func verifiedClaudePosition(e model.UsageEvent, key string) (model.UsageEvent, bool) {
	var ok bool
	e.SourcePath, e.Line, ok = claudePosition(key)
	return e, ok && e.NativeSourceKey() == key
}

func claudeRead(w EventWrite) (model.UsageEvent, bool) {
	if !nativeClaude(w) {
		return model.UsageEvent{}, false
	}
	e, ok := verifiedClaudePosition(claudeUsage(w.TS, w.ModelRaw, w.SessionID, w.RecordID, w.Tokens), w.EventKey)
	scheme, value, _ := e.NativeIdentity()
	return e, ok && slices.Contains(w.Aliases, EventAlias{App: w.App, Scheme: scheme, Value: value}) &&
		slices.ContainsFunc(w.Origins, func(o EventOrigin) bool { return o.Kind == "native_file" && o.Key == w.EventKey && o.App == w.App })
}

// A saved winner is a locator, never evidence on its own. With no saved
// winner a single verified origin identifies the persisted observation.
// Older multi-origin rows require an actual reread of their sources: the
// legacy fingerprint omits the project and cache creation tiers.
func readClaudeWinner(ctx context.Context, q *sqlcgen.Queries, row Row, old model.UsageEvent, w EventWrite) (model.UsageEvent, bool, error) {
	key, err := q.GetMeta(ctx, claudeWinnerKey(row.ID))
	if err == nil {
		id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: key})
		if errors.Is(err, sql.ErrNoRows) {
			return old, false, nil
		}
		if err != nil {
			return old, false, err
		}
		event, valid := verifiedClaudePosition(old, key)
		return event, id == row.ID && valid, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return old, false, err
	}

	const page = 64
	var winner model.UsageEvent
	var reads map[string]EventWrite
	after := ""
	for {
		keys, err := q.ListClaudeOriginKeysAfter(ctx, sqlcgen.ListClaudeOriginKeysAfterParams{EventID: row.ID, AfterKey: after, PageSize: page})
		if err != nil {
			return old, false, err
		}
		if after == "" && len(keys) == 1 {
			event, valid := verifiedClaudePosition(old, keys[0])
			return event, valid, nil
		}
		if reads == nil {
			reads = make(map[string]EventWrite, len(w.ClaudeObservations)+1)
			reads[w.EventKey] = w
			for _, v := range w.ClaudeObservations {
				if _, ok := claudeRead(v); !ok || !sameText(w.RecordID, v.RecordID) {
					return old, false, nil
				}
				// Two reads can have the same path, line and legacy digest
				// while disagreeing about the project or cache creation tiers.
				if prior, seen := reads[v.EventKey]; seen && !sameClaudeRead(prior, v) {
					return old, false, nil
				}
				reads[v.EventKey] = v
			}
		}
		for _, key := range keys {
			v, found := reads[key]
			if !found {
				return old, false, nil
			}
			if !rowContentEqual(row, v) {
				continue
			}
			if candidate, valid := verifiedClaudePosition(old, key); valid && (winner.SourcePath == "" || dedupe.ClaudeWins(candidate, winner)) {
				winner = candidate
			}
		}
		if len(keys) < page {
			break
		}
		after = keys[len(keys)-1]
	}
	return winner, winner.SourcePath != "", nil
}

func sameClaudeRead(a, b EventWrite) bool {
	return a.TS.Equal(b.TS) && a.Tokens == b.Tokens && a.ModelRaw == b.ModelRaw && a.ModelIdentity == b.ModelIdentity &&
		sameText(a.SessionID, b.SessionID) && sameText(a.RecordID, b.RecordID) && sameText(a.ProjectKey, b.ProjectKey) &&
		sameText(a.SessionInitialCWD, b.SessionInitialCWD) && sameText(a.EventCWD, b.EventCWD) && claudeCopyValue(a) == claudeCopyValue(b)
}

func selectClaudeWinner(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite, byCopy bool) (storedWriteDecision, error) {
	d := storedWriteDecision{payload: w, class: Stale}
	candidate, valid := claudeRead(w)
	if !valid || !sameText(row.RecordID, w.RecordID) || !nonempty(row.SessionID) {
		d.unprovenClaude = true
		return d, nil
	}
	t, err := row.TokensParsed()
	if err != nil {
		return d, err
	}
	old := claudeUsage(time.Unix(row.TsSeconds, row.TsNanos), row.ModelRaw, row.SessionID, row.RecordID, t)
	if !sameText(row.SessionID, w.SessionID) {
		// The original session can advance in the very scan that discovers
		// an earlier representative. First let that session prove its own
		// terminal. A copied intermediate observation cannot authorize it.
		if !byCopy || !sameClaudeObservation(row, w, t) {
			for _, member := range w.ClaudeObservations {
				if !sameText(row.SessionID, member.SessionID) || !sameClaudeTerminal(w, member) {
					continue
				}
				member.ClaudeObservations = w.ClaudeObservations
				decision, err := selectClaudeWinner(ctx, q, row, member, false)
				if err != nil {
					return d, err
				}
				if !decision.unprovenClaude && (decision.class == Update || decision.class == Unchanged) {
					d.class, d.claudeWinner = Update, w.EventKey
					return d, nil
				}
				break
			}
		}
		// A retained message alias may replay without UUID after a move.
		// Such a replay cannot change the selected session or its project.
		if !byCopy || !sameClaudeObservation(row, w, t) || !validClaudeCopy(w) {
			d.unprovenClaude = !sameClaudeObservation(row, w, t)
			return d, nil
		}
		prior, ok, err := readClaudeWinner(ctx, q, row, old, w)
		if err != nil {
			return d, err
		}
		if !ok {
			d.unprovenClaude = true
			return d, nil
		}
		d.class = Unchanged
		d.claudeWinner = prior.NativeSourceKey()
		if dedupe.EarlierCopyRepresentative(candidate, prior) {
			d.class = Update
			d.claudeWinner = w.EventKey
		}
		return d, nil
	}
	if compareObservations(candidate.TS, w.Tokens, "", old.TS, t, "") <= 0 {
		prior, ok, err := readClaudeWinner(ctx, q, row, old, w)
		if err != nil {
			return d, err
		}
		if !ok {
			d.unprovenClaude = true
			return d, nil
		}
		if dedupe.ClaudeWins(prior, candidate) {
			d.claudeWinner = prior.NativeSourceKey()
			return d, nil
		}
	}
	d.class = Update
	if rowContentEqual(row, w) {
		d.class = Unchanged
	}
	d.claudeWinner = w.EventKey
	return d, nil
}

func saveClaudeWinner(ctx context.Context, q *sqlcgen.Queries, id int64, key string) error {
	return q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: claudeWinnerKey(id), Value: key})
}

// Same-session losers provide native provenance, never a copy alias.
func withClaudeOrigins(w EventWrite) EventWrite {
	if !nativeClaude(w) || len(w.ClaudeObservations) == 0 {
		return w
	}
	seen := make(map[string]bool, len(w.Origins)+len(w.ClaudeObservations))
	for _, o := range w.Origins {
		seen[o.Key] = true
	}
	w.Origins = slices.Clone(w.Origins)
	for _, other := range w.ClaudeObservations {
		if seen[other.EventKey] || !sameText(w.RecordID, other.RecordID) {
			continue
		}
		if _, ok := claudeRead(other); !ok {
			continue
		}
		if !slices.Contains(w.Aliases, EventAlias{App: w.App, Scheme: "claude-message", Value: *other.SessionID + "|" + *other.RecordID}) {
			continue
		}
		for _, origin := range other.Origins {
			if origin.Kind == "native_file" && origin.Key == other.EventKey {
				seen[origin.Key] = true
				w.Origins = append(w.Origins, origin)
				break
			}
		}
	}
	return w
}

func (s *WriteSummary) rejectClaude(w EventWrite) {
	s.UnprovenClaude++
	if s.claudeRetry == nil {
		s.claudeRetry = make(map[string]bool)
	}
	retry := func(key string) {
		if path, _, ok := claudePosition(key); ok {
			s.claudeRetry[strings.ToLower(path)] = true
		}
	}
	retry(w.EventKey)
	for _, v := range w.ClaudeObservations {
		retry(v.EventKey)
	}
}
