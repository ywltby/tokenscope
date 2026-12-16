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

func (s *WriteSummary) retryPosition(app model.AgentKind, key string) {
	if path, _, ok := nativePosition(key, "native|"+app.String()+"|"); ok {
		s.retryPath(app, path)
	}
}

func (s *WriteSummary) retryPath(app model.AgentKind, path string) {
	if s.retryFiles == nil {
		s.retryFiles = make(map[SourceFileKey]bool)
	}
	s.retryFiles[SourceFileKey{App: app, Path: strings.ToLower(path)}] = true
}

func (s *WriteSummary) rejectNative(w EventWrite) {
	if s.UnprovenNative == nil {
		s.UnprovenNative = make(map[model.AgentKind]uint64)
	}
	s.UnprovenNative[w.App]++
	s.retryPosition(w.App, w.EventKey)
	// A terminal can disappear before the next scan. Keep the earlier
	// evidence retryable independently of its winning file.
	for _, v := range w.WorkBuddyObservations {
		s.retryPath(w.App, v.SourcePath)
	}
	for _, path := range w.WorkBuddyRetryPaths {
		s.retryPath(w.App, path)
	}
}

func nativeWinnerKey(id int64) string {
	return "native_winner_key:" + strconv.FormatInt(id, 10)
}

// Decode from the right. A decimal line number cannot be compared as part
// of a string, and the source path can itself contain a delimiter.
func nativePosition(key, prefix string) (string, uint64, bool) {
	raw, ok := strings.CutPrefix(key, prefix)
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

func positionedUsage(app model.AgentKind, at time.Time, raw string, session, record *string, tokens model.TokenCounts) model.UsageEvent {
	return model.UsageEvent{
		Agent: app, TS: at.UTC(), Model: raw, SessionID: queryText(session, ""), RecordID: queryText(record, ""),
		InputTokens: tokens.Input, OutputTokens: tokens.Output, CacheWriteTokens: tokens.CacheWrite, CacheReadTokens: tokens.CacheRead,
	}
}

func verifiedPosition(e model.UsageEvent, key string) (model.UsageEvent, bool) {
	var ok bool
	e.SourcePath, e.Line, ok = nativePosition(key, "native|"+e.Agent.String()+"|")
	return e, ok && e.NativeSourceKey() == key
}

// Only verify the legacy digest against a row that already owns the origin.
// Incoming writes must always prove their position with the current format.
func storedPosition(e model.UsageEvent, key string) (model.UsageEvent, bool) {
	e, ok := verifiedPosition(e, key)
	return e, ok || e.SourcePath != "" && e.HasFingerprintSeparator() && e.LegacyNativeSourceKey() == key
}

// Only native files participate in position ordering. Imports, cache keys
// and the mirror of a historical count have different identity rules.
func rankedObservation(w EventWrite) (model.UsageEvent, bool) {
	if w.Precedence != NativeLog || (w.App != model.Codex && w.App != model.WorkBuddy && w.App != model.WorkBuddyAI) {
		return model.UsageEvent{}, false
	}
	if !slices.ContainsFunc(w.Origins, func(o EventOrigin) bool {
		return o.Kind == "native_file" && o.App == w.App && o.Key == w.EventKey
	}) {
		return model.UsageEvent{}, false
	}
	return verifiedPosition(positionedUsage(w.App, w.TS, w.ModelRaw, w.SessionID, w.RecordID, w.Tokens), w.EventKey)
}

// The event key anchors the original insertion, not necessarily the current
// payload. A saved position must still belong to this row and reproduce its
// fingerprint. On older rows look only at their own native origins. These
// keys do not encode the project, so only an actual read may supply a new one.
func previousPosition(ctx context.Context, q *sqlcgen.Queries, id int64, old model.UsageEvent) (model.UsageEvent, bool, error) {
	key, err := q.GetMeta(ctx, nativeWinnerKey(id))
	if err == nil {
		owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: key})
		if errors.Is(err, sql.ErrNoRows) {
			return old, false, nil
		}
		e, ok := storedPosition(old, key)
		return e, ok && owner == id, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return old, false, err
	}

	var best model.UsageEvent
	err = visitNativeOrigins(ctx, q, id, old.Agent, func(k string) bool {
		if e, ok := storedPosition(old, k); ok && (best.SourcePath == "" || dedupe.NativeWins(e, best)) {
			best = e
		}
		return true
	})
	return best, best.SourcePath != "", err
}

// Stop when the visitor has enough evidence. Stay within this fact's
// native origins even when the same source position has been reused.
func visitNativeOrigins(ctx context.Context, q *sqlcgen.Queries, id int64, app model.AgentKind, visit func(string) bool) error {
	const page = 64
	after := ""
	for {
		keys, err := q.ListNativeOriginKeysAfter(ctx, sqlcgen.ListNativeOriginKeysAfterParams{EventID: id, App: app.String(), AfterKey: after, PageSize: page})
		if err != nil {
			return err
		}
		for _, k := range keys {
			if !visit(k) {
				return nil
			}
		}
		if len(keys) < page {
			return nil
		}
		after = keys[len(keys)-1]
	}
}

func selectNativeWinner(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite, candidate model.UsageEvent) (storedWriteDecision, error) {
	d := storedWriteDecision{class: Stale, payload: w}
	// A model change can remove the last separator from a formerly
	// colliding reading. A foreign alias cannot authorize an update.
	if (w.App == model.WorkBuddy || w.App == model.WorkBuddyAI) &&
		(!sameText(row.SessionID, w.SessionID) || !sameText(row.RecordID, w.RecordID)) {
		d.unprovenNative = true
		return d, nil
	}
	t, err := row.TokensParsed()
	if err != nil {
		return d, err
	}
	old := positionedUsage(w.App, time.Unix(row.TsSeconds, row.TsNanos), row.ModelRaw, row.SessionID, row.RecordID, t)
	if candidate.TS.Equal(old.TS) && w.Tokens.Total().Cmp(t.Total()) == 0 {
		prior, ok, err := previousPosition(ctx, q, row.ID, old)
		if err != nil {
			return d, err
		}
		if !ok {
			// A legacy cache or model-only correction can lack a native
			// locator. A complete matching read adds evidence without
			// choosing between conflicting versions or replacing the fact.
			if rowContentEqual(row, w) {
				d.class = Unchanged
			} else {
				d.unprovenNative = true
			}
			return d, nil
		}
		old = prior
	}
	if dedupe.NativeWins(old, candidate) {
		return d, nil
	}
	// A higher position may carry exactly the same content. Persist it
	// even then, so that an intermediate position cannot take over later.
	d.class = Update
	if rowContentEqual(row, w) {
		d.class = Unchanged
	}
	if d.class == Update || old.SourcePath != candidate.SourcePath || old.Line != candidate.Line {
		d.nativeWinner = w.EventKey
	}
	return d, nil
}
