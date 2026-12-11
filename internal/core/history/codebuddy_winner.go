package history

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

const (
	codeBuddyNativeKeyPrefix = "native|codebuddy-cli|"
	codeBuddyNativeKeyEnd    = "native|codebuddy-cli}" // exclusive bytewise end of the prefix
	codeBuddyOriginPageSize  = 64
)

func codeBuddyWinnerMetaKey(id int64) string {
	return "codebuddy_winner_key:" + strconv.FormatInt(id, 10)
}

// classifyStoredRow compares CodeBuddy's current winner, not the first
// observation that still anchors its stable row key. The bool promotes
// provenance when the causal winner changes but its payload does not.
func classifyStoredRow(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite, byCopy bool) (WriteClass, bool, error) {
	if w.App != model.CodeBuddyCLI || w.Precedence != NativeLog || row.OriginRank != int64(NativeLog) {
		class, err := classifyRow(row, w, byCopy)
		return class, false, err
	}
	old, err := row.TokensParsed()
	if err != nil {
		return "", false, err
	}
	at := time.Unix(row.TsSeconds, row.TsNanos)
	rank := compareObservations(w.TS, w.Tokens, "", at, old, "")
	switch {
	case rank > 0:
		return Update, false, nil
	case rank < 0:
		return Stale, false, nil
	}
	winner, err := codeBuddyWinnerKey(ctx, q, row, at, old)
	if err != nil {
		return "", false, err
	}
	if rowContentEqual(row, w) {
		return Unchanged, w.EventKey > winner, nil
	}
	if winner != "" && w.EventKey >= winner {
		return Update, false, nil
	}
	// An old row without provenance is still an observed fact. Another
	// equal-time, equal-total payload cannot prove it should replace it.
	return Stale, false, nil
}

func codeBuddyWinnerKey(ctx context.Context, q *sqlcgen.Queries, row Row, at time.Time, tokens model.TokenCounts) (string, error) {
	e := model.UsageEvent{
		Agent: model.CodeBuddyCLI, TS: at, Model: row.ModelRaw, SessionID: queryText(row.SessionID, ""),
		RecordID: queryText(row.RecordID, ""), InputTokens: tokens.Input, OutputTokens: tokens.Output,
		CacheWriteTokens: tokens.CacheWrite, CacheReadTokens: tokens.CacheRead,
	}
	stored, err := q.GetMeta(ctx, codeBuddyWinnerMetaKey(row.ID))
	if err == nil && codeBuddyOriginMatches(e, stored) {
		return stored, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	// Legacy histories did not retain the selected key. Origins include
	// losing observations too; only keys that reproduce the saved usage
	// can prove its rank. Reconstruct on demand, one event and page at a time.
	before := codeBuddyNativeKeyEnd
	for {
		keys, err := q.ListCodeBuddyOriginKeysBefore(ctx, sqlcgen.ListCodeBuddyOriginKeysBeforeParams{
			EventID: row.ID, BeforeKey: before, PageSize: codeBuddyOriginPageSize,
		})
		if err != nil {
			return "", err
		}
		for _, key := range keys {
			if codeBuddyOriginMatches(e, key) {
				return key, nil
			}
		}
		if len(keys) < codeBuddyOriginPageSize {
			return "", nil
		}
		before = keys[len(keys)-1]
	}
}

func codeBuddyOriginMatches(e model.UsageEvent, key string) bool {
	rest, ok := strings.CutPrefix(key, codeBuddyNativeKeyPrefix)
	if !ok {
		return false
	}
	digestSep := strings.LastIndexByte(rest, '|')
	if digestSep < 0 {
		return false
	}
	// Parse from the end, since a native file name may contain '|'.
	fileLine := rest[:digestSep]
	lineSep := strings.LastIndexByte(fileLine, '|')
	if lineSep <= 0 {
		return false
	}
	line, err := strconv.ParseUint(fileLine[lineSep+1:], 10, 64)
	if err != nil {
		return false
	}
	e.SourcePath, e.Line = fileLine[:lineSep], line
	return e.NativeSourceKey() == key
}

// A fresh request needs no extra metadata: its anchor already records the
// first observation. Store only a distinct winning key in the facts transaction.
func saveCodeBuddyWinnerKey(ctx context.Context, q *sqlcgen.Queries, id int64, stableKey, winnerKey string) error {
	key := codeBuddyWinnerMetaKey(id)
	if stableKey == winnerKey {
		return q.DeleteMeta(ctx, key)
	}
	return q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: key, Value: winnerKey})
}
