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

func claudePosition(key string) (string, uint64, bool) {
	return nativePosition(key, claudePrefix)
}

func claudeUsage(ts time.Time, modelRaw string, session, record *string, t model.TokenCounts) model.UsageEvent {
	return model.UsageEvent{Agent: model.ClaudeCode, TS: ts.UTC(), Model: modelRaw, SessionID: *session, RecordID: *record,
		InputTokens: t.Input, OutputTokens: t.Output, CacheWriteTokens: t.CacheWrite, CacheReadTokens: t.CacheRead,
		CacheWrite5m: t.CacheWrite5m, CacheWrite1h: t.CacheWrite1h, CacheWriteSplitKnown: t.CacheWriteSplitKnown}
}

func claudeRead(w EventWrite) (model.UsageEvent, bool) {
	if !nativeClaude(w) {
		return model.UsageEvent{}, false
	}
	e, ok := verifiedPosition(claudeUsage(w.TS, w.ModelRaw, w.SessionID, w.RecordID, w.Tokens), w.EventKey)
	scheme, value, _ := e.NativeIdentity()
	return e, ok && slices.Contains(w.Aliases, EventAlias{App: w.App, Scheme: scheme, Value: value}) &&
		slices.ContainsFunc(w.Origins, func(o EventOrigin) bool { return o.Kind == "native_file" && o.Key == w.EventKey && o.App == w.App })
}

// A verified read may account for both a pre-framing origin and its
// replacement. These spellings only verify links owned by the old group.
func claudeOriginKeys(event model.UsageEvent, current string) []string {
	if event.HasFingerprintSeparator() {
		if old := event.LegacyNativeSourceKey(); old != current {
			return []string{current, old}
		}
	}
	return []string{current}
}

// A saved winner is a locator, never evidence on its own. With no saved
// winner a single verified origin identifies the persisted observation.
// Older multi-origin rows require an actual reread of their sources: the
// legacy fingerprint omits the project and cache creation tiers.
func readClaudeWinner(ctx context.Context, q *sqlcgen.Queries, row Row, old model.UsageEvent, w EventWrite) (model.UsageEvent, string, error) {
	key, err := q.GetMeta(ctx, claudeWinnerKey(row.ID))
	if err == nil {
		id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: key})
		if errors.Is(err, sql.ErrNoRows) {
			return old, "", nil
		}
		if err != nil {
			return old, "", err
		}
		event, valid := storedPosition(old, key)
		if id != row.ID || !valid {
			return old, "", nil
		}
		return event, key, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return old, "", err
	}

	const page = 64
	var winner model.UsageEvent
	var winnerKey string
	var reads map[string]EventWrite
	after := ""
	for {
		keys, err := q.ListNativeOriginKeysAfter(ctx, sqlcgen.ListNativeOriginKeysAfterParams{EventID: row.ID, App: model.ClaudeCode.String(), AfterKey: after, PageSize: page})
		if err != nil {
			return old, "", err
		}
		if after == "" && len(keys) == 1 {
			event, valid := storedPosition(old, keys[0])
			if !valid {
				return old, "", nil
			}
			return event, keys[0], nil
		}
		if reads == nil {
			reads = make(map[string]EventWrite, len(w.ClaudeObservations)+1)
			for i := -1; i < len(w.ClaudeObservations); i++ {
				v := w
				if i >= 0 {
					v = w.ClaudeObservations[i]
				}
				event, ok := claudeRead(v)
				if !ok || !sameText(w.RecordID, v.RecordID) {
					return old, "", nil
				}
				// Two reads can have the same path, line and legacy digest
				// while disagreeing about the project or cache creation tiers.
				for _, k := range claudeOriginKeys(event, v.EventKey) {
					if prior, seen := reads[k]; seen && !sameClaudeRead(prior, v) {
						return old, "", nil
					}
					reads[k] = v
				}
			}
		}
		for _, key := range keys {
			v, found := reads[key]
			if !found {
				return old, "", nil
			}
			if !rowContentEqual(row, v) {
				continue
			}
			if candidate, valid := storedPosition(old, key); valid && (winner.SourcePath == "" || dedupe.ClaudeWins(candidate, winner)) {
				winner, winnerKey = candidate, key
			}
		}
		if len(keys) < page {
			break
		}
		after = keys[len(keys)-1]
	}
	return winner, winnerKey, nil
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
		prior, key, err := readClaudeWinner(ctx, q, row, old, w)
		if err != nil {
			return d, err
		}
		if key == "" {
			d.unprovenClaude = true
			return d, nil
		}
		d.class = Unchanged
		d.claudeWinner = key
		if dedupe.EarlierCopyRepresentative(candidate, prior) {
			d.class = Update
			d.claudeWinner = w.EventKey
		}
		return d, nil
	}
	if compareObservations(candidate.TS, w.Tokens, "", old.TS, t, "") <= 0 {
		prior, key, err := readClaudeWinner(ctx, q, row, old, w)
		if err != nil {
			return d, err
		}
		if key == "" {
			d.unprovenClaude = true
			return d, nil
		}
		if dedupe.ClaudeWins(prior, candidate) {
			d.claudeWinner = key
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
		if !slices.Contains(w.Aliases, EventAlias{App: w.App, Scheme: "claude-message", Value: model.IdentityPair(*other.SessionID, *other.RecordID)}) {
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
	s.retryPosition(w.App, w.EventKey)
	for _, v := range w.ClaudeObservations {
		s.retryPosition(w.App, v.EventKey)
	}
}
