package history

import (
	"context"
	"database/sql"
	"errors"
	"slices"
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

func nativeCodeBuddy(w EventWrite) bool {
	return w.App == model.CodeBuddyCLI && w.Precedence == NativeLog
}

func codeBuddyUsage(at time.Time, raw string, session, record *string, tokens model.TokenCounts) model.UsageEvent {
	return model.UsageEvent{
		Agent: model.CodeBuddyCLI, TS: at.Round(0).UTC(), Model: raw,
		SessionID: queryText(session, ""), RecordID: queryText(record, ""),
		InputTokens: tokens.Input, OutputTokens: tokens.Output,
		CacheWriteTokens: tokens.CacheWrite, CacheReadTokens: tokens.CacheRead,
	}
}

func codeBuddyWriteUsage(w EventWrite) model.UsageEvent {
	return codeBuddyUsage(w.TS, w.ModelRaw, w.SessionID, w.RecordID, w.Tokens)
}

func codeBuddyNativeOrigin(w EventWrite) bool {
	return slices.ContainsFunc(w.Origins, func(o EventOrigin) bool {
		return o.Kind == "native_file" && o.Key == w.EventKey
	}) && codeBuddyOriginMatches(codeBuddyWriteUsage(w), w.EventKey)
}

func validateCodeBuddyObservations(w EventWrite) error {
	if !nativeCodeBuddy(w) || !codeBuddyNativeOrigin(w) {
		return errors.New("CodeBuddy CLI 同轮观察缺少原生来源")
	}
	scheme, identity, ok := codeBuddyWriteUsage(w).NativeIdentity()
	if !ok || !slices.Contains(w.Aliases, EventAlias{App: w.App, Scheme: scheme, Value: identity}) {
		return errors.New("CodeBuddy CLI 同轮观察缺少同一请求身份")
	}
	for _, o := range w.CodeBuddyObservations {
		if !nativeCodeBuddy(o) || len(o.CodeBuddyObservations) != 0 ||
			!sameText(w.SessionID, o.SessionID) || !sameText(w.RecordID, o.RecordID) || !codeBuddyNativeOrigin(o) {
			return errors.New("CodeBuddy CLI 同轮观察不属于同一请求")
		}
		if err := validateWrite(o); err != nil {
			return err
		}
	}
	return nil
}

// Include the losing observations in identity resolution as well as when
// adding evidence. If one has another owner, normal identity checks reject
// the write rather than silently reassigning the source.
func withCodeBuddyEvidence(w EventWrite) EventWrite {
	if len(w.CodeBuddyObservations) == 0 {
		return w
	}
	w.Origins, w.Aliases = slices.Clone(w.Origins), slices.Clone(w.Aliases)
	origins := make(map[[2]string]bool, len(w.Origins)+len(w.CodeBuddyObservations))
	for _, o := range w.Origins {
		origins[[2]string{o.Kind, o.Key}] = true
	}
	aliases := make(map[EventAlias]bool, len(w.Aliases))
	for _, a := range w.Aliases {
		aliases[a] = true
	}
	for _, observation := range w.CodeBuddyObservations {
		for _, o := range observation.Origins {
			key := [2]string{o.Kind, o.Key}
			if !origins[key] {
				w.Origins = append(w.Origins, o)
				origins[key] = true
			}
		}
		for _, a := range observation.Aliases {
			if !aliases[a] {
				w.Aliases = append(w.Aliases, a)
				aliases[a] = true
			}
		}
	}
	return w
}

// With no prior fact, the best actual observation anchors the one inserted
// row. The rank is identical to the ordering used by the in-memory deduper.
func bestCodeBuddyObservation(w EventWrite) EventWrite {
	best := w
	for _, o := range w.CodeBuddyObservations {
		if compareObservations(o.TS.Round(0), o.Tokens, o.EventKey, best.TS.Round(0), best.Tokens, best.EventKey) > 0 {
			best = o
		}
	}
	return best
}

type storedWriteDecision struct {
	class   WriteClass
	payload EventWrite
	meta    *codeBuddyMetaUpdate
}

type codeBuddyMetaUpdate struct {
	before, after string
}

func classifyStoredRow(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite, byCopy bool) (storedWriteDecision, error) {
	if nativeCodeBuddy(w) && row.OriginRank == int64(NativeLog) {
		return selectCodeBuddyWinner(ctx, q, row, w)
	}
	w = bestCodeBuddyObservation(w)
	class, err := classifyRow(row, w, byCopy)
	return storedWriteDecision{class: class, payload: w}, err
}

// A proof group shares all fields encoded by the digest, but occurrences can
// differ in path, line, or directory context. Only the best actually read key
// can authorize directory changes, and only if it is the proved winner.
type codeBuddyProof struct {
	payload model.UsageEvent
	key     string
	read    *EventWrite
}

func selectCodeBuddyWinner(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite) (storedWriteDecision, error) {
	oldTokens, err := row.TokensParsed()
	if err != nil {
		return storedWriteDecision{}, err
	}
	oldTime := time.Unix(row.TsSeconds, row.TsNanos)
	bestRead := bestCodeBuddyObservation(w)
	bestTime, bestTokens := bestRead.TS.Round(0), bestRead.Tokens
	rank := compareObservations(bestTime, bestTokens, "", oldTime, oldTokens, "")
	groups := make([]codeBuddyProof, 0, len(w.CodeBuddyObservations)+2)
	oldGroup := -1
	if rank <= 0 {
		oldGroup = 0
		groups = append(groups, codeBuddyProof{payload: codeBuddyUsage(oldTime, row.ModelRaw, row.SessionID, row.RecordID, oldTokens)})
	}
	if rank >= 0 {
		indices := make(map[model.UsageEvent]int)
		if oldGroup >= 0 {
			indices[groups[oldGroup].payload] = oldGroup
		}
		add := func(o EventWrite) {
			if compareObservations(o.TS.Round(0), o.Tokens, "", bestTime, bestTokens, "") != 0 {
				return
			}
			payload := codeBuddyWriteUsage(o)
			i, ok := indices[payload]
			if !ok {
				i = len(groups)
				indices[payload] = i
				groups = append(groups, codeBuddyProof{payload: payload})
			}
			group := &groups[i]
			if group.read == nil || o.EventKey > group.read.EventKey {
				group.read = &o
			}
			if o.EventKey > group.key && codeBuddyOriginMatches(payload, o.EventKey) {
				group.key = o.EventKey
			}
		}
		add(w)
		for _, o := range w.CodeBuddyObservations {
			add(o)
		}
	}

	prior, err := q.GetMeta(ctx, codeBuddyWinnerMetaKey(row.ID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return storedWriteDecision{}, err
	}
	for _, key := range [...]string{row.EventKey, prior} {
		improveCodeBuddyProofs(groups, key)
	}
	if err := readCodeBuddyProofs(ctx, q, row.ID, groups); err != nil {
		return storedWriteDecision{}, err
	}

	best := 0
	// A legacy fact whose key is unknown cannot lose a time/total tie.
	if oldGroup < 0 || groups[oldGroup].key != "" {
		for i := range groups {
			if groups[i].key > groups[best].key {
				best = i
			}
		}
	}
	selected := groups[best]
	decision := storedWriteDecision{class: Stale, meta: &codeBuddyMetaUpdate{before: prior, after: selected.key}}
	if selected.read == nil {
		return decision, nil
	}
	if best == oldGroup {
		decision.class = Unchanged
		if selected.read.EventKey != selected.key {
			return decision, nil
		}
	}
	payload := *selected.read
	if selected.read.EventKey != selected.key {
		// This replica proves the buckets of a better historical key, not
		// that observation's directory context. Keep the existing context.
		payload.ProjectKey, payload.SessionInitialCWD, payload.EventCWD = row.ProjectKey, row.SessionInitialCwd, row.EventCwd
	}
	decision.class = Unchanged
	if !rowContentEqual(row, payload) {
		decision.class, decision.payload = Update, payload
	}
	return decision, nil
}

// Returns whether any candidate could outrank its existing proof with this
// key. Keys arrive descending, so when none can improve the scan is complete.
func improveCodeBuddyProofs(groups []codeBuddyProof, key string) bool {
	potential := false
	for i := range groups {
		g := &groups[i]
		if key > g.key {
			potential = true
			if codeBuddyOriginMatches(g.payload, key) {
				g.key = key
			}
		}
	}
	return potential
}

func readCodeBuddyProofs(ctx context.Context, q *sqlcgen.Queries, eventID int64, groups []codeBuddyProof) error {
	before := codeBuddyNativeKeyEnd
	for {
		keys, err := q.ListCodeBuddyOriginKeysBefore(ctx, sqlcgen.ListCodeBuddyOriginKeysBeforeParams{
			EventID: eventID, BeforeKey: before, PageSize: codeBuddyOriginPageSize,
		})
		if err != nil {
			return err
		}
		for _, key := range keys {
			if !improveCodeBuddyProofs(groups, key) {
				return nil
			}
		}
		if len(keys) < codeBuddyOriginPageSize {
			return nil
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

// Store only a proved key distinct from the original row anchor. An old
// winner may advance independently of the fact even when this write is stale.
func saveCodeBuddyWinnerKey(ctx context.Context, q *sqlcgen.Queries, id int64, anchor string, update codeBuddyMetaUpdate) error {
	next := update.after
	if next == anchor {
		next = ""
	}
	if next == update.before {
		return nil
	}
	key := codeBuddyWinnerMetaKey(id)
	if next == "" {
		return q.DeleteMeta(ctx, key)
	}
	return q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: key, Value: next})
}
