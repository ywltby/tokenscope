package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

type WritePrecedence int64

const (
	CcsImport WritePrecedence = iota
	NativeLog
)

type EventAlias struct {
	App           model.AgentKind
	Scheme, Value string
}

type EventOrigin struct {
	Kind, Key                    string
	App                          model.AgentKind
	ImportRunID                  *int64
	ParserRevision               int64
	SourceModelRaw, PricingModel *string
	SourceCostUSD                *decimal.Decimal
	TSPrecisionSeconds           bool
	// Transient evidence from the validated source snapshot.
	CCSSuccessfulProxy bool
}

type EventWrite struct {
	MiMoWorkspace                                                *model.MiMoWorkspaceContext `json:"-"`
	MiMoPendingReason                                            string
	MiMoZeroDirectory                                            bool
	MiMoCWDSource                                                *model.MiMoDirectorySource
	MiMoRootSource                                               *model.MiMoProjectSource
	miMoCWDDecision                                              miMoDirectoryDecision
	miMoPastSignatures                                           []string
	MiMoSignature, MiMoUsageSignature                            string
	MiMoSessionDirectory, MiMoDirectoryScope                     string
	MiMoPending, MiMoStepVerified                                bool
	ModelMissing, MiMoImported                                   bool
	CWDEvidence, MiMoSource                                      string
	SourceUpdatedMS                                              int64
	ObservedRequests                                             int64
	RequestUsage                                                 string
	CodexSettings                                                model.CodexSettings
	EventKey                                                     string
	App                                                          model.AgentKind
	TS, ObservedAt                                               time.Time
	ModelRaw, ModelIdentity                                      string
	SessionID, RecordID, ProjectKey, SessionInitialCWD, EventCWD *string
	Tokens                                                       model.TokenCounts
	Precedence                                                   WritePrecedence
	Aliases                                                      []EventAlias
	Origins                                                      []EventOrigin
	SourceFile                                                   string
	DSHAddOnly                                                   bool
	// CodeBuddyObservations are additional distinct, native reads of this request in the same round.
	CodeBuddyObservations []EventWrite
	// ClaudeObservations retain complete readings for legacy proof checks.
	// Only session-terminal observations may supply a cross-session alias.
	ClaudeObservations []EventWrite
	// Earlier readings supply position evidence only, never the payload.
	WorkBuddyObservations []model.UsageEvent
	// Other files may supply the next terminal but cannot prove a split.
	WorkBuddyRetryPaths []string
	// A single validated CCS donor can prove a previously imported
	// session row. Never count this observation as a new origin.
	CCSSession *EventWrite
	// Verified during preview and rechecked before commit.
	cacheRepair *priorProxyTransfer
	// Set only for a unique redistribution of a complete CCS snapshot.
	PreviousProxy *ClaudeProxyClaims
	// Set on both proxies when different generations wrote the two
	// spellings of a single verified CCS donor to separate rows.
	ProxySplit *ClaudeProxySplit
	// A legacy group unresolved by session matching must be fully
	// accounted for by the declaring proxies in this snapshot.
	RequireProxyDeclaration bool
	// The declared proxy arrived after its message had been donated.
	declaration *claudeDeclaration
}

type EventRetraction struct {
	App                  model.AgentKind
	Scheme, EventKey     string
	Rank                 int
	TS                   time.Time
	StrongID, SourceFile string
}

type WriteSummary struct {
	MiMoConflicts              map[string]uint64
	MiMoRepeated, MiMoRetained uint64
	ImportCorrections
	Inserted, Updated, Deleted, Unchanged, Conflicts, Stale, AliasesAdded, OriginsAdded, Merged, OverlapCandidates uint64
	ModelsCorrected, AmbiguousModels, AmbiguousQuotaPairs                                                          uint64
	InsertedTokens, RemovedTokens                                                                                  model.BigTokenCounts
	ZCodeConflicts                                                                                                 map[string]uint64
	ZCodeLegacySessions                                                                                            map[string]uint64
	QoderConflicts                                                                                                 map[SourceFileKey]uint64 // keyed by application and path across roots
	UnprovenNative                                                                                                 map[model.AgentKind]uint64
	UnprovenClaude                                                                                                 uint64
	AmbiguousClaudeProxies                                                                                         uint64
	retryFiles                                                                                                     map[SourceFileKey]bool
}

type WriteClass string

const (
	Insert           WriteClass = "insert"
	Update           WriteClass = "update"
	Unchanged        WriteClass = "unchanged"
	Conflict         WriteClass = "conflict"
	Stale            WriteClass = "stale"
	OverlapCandidate WriteClass = "overlap_candidate"
)

// ValidateEventWrite checks an observation before it is added to a larger batch.
func ValidateEventWrite(w EventWrite) error { return validateWrite(w) }

func validateWrite(w EventWrite) error {
	if _, err := model.ParseAgentKind(w.App.String()); err != nil {
		return err
	}
	if w.EventKey == "" || strings.TrimSpace(w.ModelRaw) == "" || strings.TrimSpace(w.ModelIdentity) == "" {
		return errors.New("事件来源键、模型名称或模型身份为空")
	}
	if w.Precedence != CcsImport && w.Precedence != NativeLog {
		return errors.New("无效的事件来源优先级")
	}
	t := w.Tokens
	if err := (model.UsageEvent{InputTokens: t.Input, OutputTokens: t.Output, CacheWriteTokens: t.CacheWrite, CacheReadTokens: t.CacheRead,
		CacheWrite5m: t.CacheWrite5m, CacheWrite1h: t.CacheWrite1h, CacheWriteSplitKnown: t.CacheWriteSplitKnown}).ValidateBuckets(); err != nil {
		return err
	}
	for _, a := range w.Aliases {
		if a.App != w.App || a.Scheme == "" || a.Value == "" {
			return fmt.Errorf("无效的事件别名（来源键 %s）", w.EventKey)
		}
	}
	for _, o := range w.Origins {
		if o.App != w.App || o.Kind == "" || o.Key == "" {
			return fmt.Errorf("无效的事件来源（来源键 %s）", w.EventKey)
		}
	}
	if w.App == model.DeepSeekHarness && w.Precedence == NativeLog {
		return validateDSHWrite(w)
	}
	if len(w.CodeBuddyObservations) != 0 {
		return validateCodeBuddyObservations(w)
	}
	if w.App == model.MiMo {
		return validateMiMo(w)
	}
	if w.App == model.ZCode {
		return validateZCodeWrite(w)
	}
	if isQoderApp(w.App) {
		return validateQoderWrite(w)
	}
	return nil
}

func (d *DB) ApplyLegacy(ctx context.Context, writes []EventWrite) (WriteSummary, bool, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return WriteSummary{}, false, err
	}
	defer tx.Rollback()
	q := sqlcgen.New(d.db).WithTx(tx)
	done, err := legacyMigrated(ctx, q)
	if err != nil || done {
		return WriteSummary{}, false, err
	}
	gen, err := readGeneration(ctx, q)
	if err != nil {
		return WriteSummary{}, false, err
	}
	var summary WriteSummary
	changed, err := writeEventsInTx(ctx, q, writes, gen, false, &summary)
	if err != nil {
		return WriteSummary{}, false, err
	}
	if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: legacyMigrationKey, Value: "done"}); err != nil {
		return WriteSummary{}, false, err
	}
	if changed {
		if err := bumpGeneration(ctx, q); err != nil {
			return WriteSummary{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return WriteSummary{}, false, err
	}
	return summary, true, nil
}

func weakCodex(w EventWrite) bool {
	return w.App == model.Codex && w.RecordID == nil
}

func codexMirror(w EventWrite) *EventOrigin {
	if w.App == model.Codex && w.RecordID != nil && len(w.Origins) > 1 {
		for i := range w.Origins {
			if o := &w.Origins[i]; o.Kind == "native_file" && o.Key != w.EventKey {
				return o
			}
		}
	}
	return nil
}

func writeAllowed(row Row, w EventWrite) bool {
	return !weakCodex(w) || row.App != string(model.Codex) || !nonempty(row.RecordID)
}

func nonempty(s *string) bool { return s != nil && *s != "" }

func sameText(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func readHits(ctx context.Context, q *sqlcgen.Queries, w EventWrite) (rows []Row, byCopy bool, err error) {
	seen := make(map[int64]bool)
	add := func(id int64, getErr error) (bool, error) {
		if errors.Is(getErr, sql.ErrNoRows) {
			return false, nil
		}
		if getErr != nil {
			return false, getErr
		}
		if seen[id] {
			return true, nil
		}
		row, err := q.GetEvent(ctx, id)
		if err != nil {
			return false, err
		}
		if !writeAllowed(Row(row), w) {
			return false, nil
		}
		if row.App != w.App.String() {
			return false, errors.New("事件身份指向其他应用")
		}
		seen[id] = true
		rows = append(rows, Row(row))
		return true, nil
	}
	if _, err := add(q.FindEventByKey(ctx, w.EventKey)); err != nil {
		return nil, false, err
	}
	for _, o := range w.CodeBuddyObservations {
		if o.EventKey != w.EventKey {
			if _, err := add(q.FindEventByKey(ctx, o.EventKey)); err != nil {
				return nil, false, err
			}
		}
	}
	mirror := codexMirror(w)
	for _, o := range w.Origins {
		if mirror != nil && o.Kind == mirror.Kind && o.Key == mirror.Key {
			continue
		}
		if _, err := add(q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: o.Kind, OriginKey: o.Key})); err != nil {
			return nil, false, err
		}
	}
	for _, a := range w.Aliases {
		hit, err := add(q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: a.Value}))
		if err != nil {
			return nil, false, err
		}
		byCopy = byCopy || (hit && a.Scheme == "claude-copy")
		if c := w.PreviousProxy; c != nil && c.legacy[a.Value] != "" {
			if _, err := add(q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: a.Scheme, Value: c.legacy[a.Value]})); err != nil {
				return nil, false, err
			}
		}
	}
	if row, ok, err := oldSessionHit(ctx, q, w); err != nil {
		return nil, false, err
	} else if ok && !seen[row.ID] {
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		if row, ok, err := legacyPairHit(ctx, q, w); err != nil {
			return nil, false, err
		} else if ok {
			return []Row{row}, false, nil
		}
	}
	if len(rows) == 0 && w.App == model.Codex && nonempty(w.SessionID) && nonempty(w.RecordID) &&
		len(w.Aliases) == 1 && w.Aliases[0].Scheme == "codex-response" && strings.HasPrefix(w.Aliases[0].Value, "codex|2|") {
		// A moved rollout may have only the ambiguous v1 alias in history.
		// Treat it as a hint, never as proof of the split between IDs.
		id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{
			App: w.App.String(), Scheme: "codex-response", Value: "codex|1|" + *w.SessionID + "|" + *w.RecordID,
		})
		if err == nil {
			old, err := q.GetEvent(ctx, id)
			if err != nil {
				return nil, false, err
			}
			if old.App == w.App.String() && sameText(old.SessionID, w.SessionID) && sameText(old.RecordID, w.RecordID) {
				return []Row{Row(old)}, false, nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}
	if len(rows) == 0 && mirror != nil {
		if _, err := add(q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: mirror.Kind, OriginKey: mirror.Key})); err != nil {
			return nil, false, err
		}
	}
	return rows, byCopy, nil
}

func (d *DB) ClassifyWrite(ctx context.Context, w EventWrite) (WriteClass, error) {
	if err := validateWrite(w); err != nil {
		return "", err
	}
	s, err := d.ReadSnapshot(ctx)
	if err != nil {
		return "", err
	}
	defer s.Close()
	rows, byCopy, err := readHits(ctx, s.q, withCodeBuddyEvidence(w))
	if err != nil {
		return "", err
	}
	switch len(rows) {
	case 0:
		if len(w.Aliases) == 0 {
			overlap, err := hasOverlap(ctx, s.q, w)
			if err != nil {
				return "", err
			}
			if overlap {
				return OverlapCandidate, nil
			}
		}
		return Insert, nil
	case 1:
		decision, err := classifyStoredRow(ctx, s.q, rows[0], w, byCopy)
		return decision.class, err
	default:
		return "", errors.New("身份冲突：多个身份分别指向不同事件")
	}
}

type storedWriteDecision struct {
	class             WriteClass
	payload           EventWrite
	meta              *codeBuddyMetaUpdate
	legacySession     bool
	nativeWinner      string
	unprovenNative    bool
	claudeWinner      string
	unprovenClaude    bool
	codexSettingsOnly bool
}

func classifyStoredRow(ctx context.Context, q *sqlcgen.Queries, row Row, w EventWrite, byCopy bool) (storedWriteDecision, error) {
	if w.App == model.MiMo {
		return classifyMiMo(row, w)
	}
	if w.App == model.ZCode && row.SessionID == nil && !nonempty(w.SessionID) {
		return classifyNullableZCodeSession(ctx, q, row, w)
	}
	if nativeCodeBuddy(w) && row.OriginRank == int64(NativeLog) {
		return selectCodeBuddyWinner(ctx, q, row, w)
	}
	if nativeClaude(w) && row.OriginRank == int64(NativeLog) {
		return selectClaudeWinner(ctx, q, row, w, byCopy)
	}
	if candidate, ok := rankedObservation(w); ok {
		if row.OriginRank == int64(NativeLog) && !(codexMirror(w) != nil && !nonempty(row.RecordID)) {
			d, err := selectNativeWinner(ctx, q, row, w, candidate)
			// Enrich only an exact replay after deciding the native winner.
			// Keep its original event key, observation time and parser revision.
			if err == nil && w.App == model.Codex && d.class == Unchanged && row.canFillCodexSettings(w.CodexSettings) {
				d.class, d.codexSettingsOnly = Update, true
			}
			return d, err
		}
		// A first native observation may replace a CCS row or strengthen
		// a Codex count. Keep the established precedence checks.
		class, err := classifyRow(row, w, byCopy)
		d := storedWriteDecision{class: class, payload: w}
		if class == Update {
			d.nativeWinner = w.EventKey
		}
		return d, err
	}
	w = bestCodeBuddyObservation(w)
	class, err := classifyImportRow(ctx, q, row, w, byCopy)
	d := storedWriteDecision{class: class, payload: w}
	// Promotion keeps the original CCS event key. Persist the actual
	// native terminal before the other streaming origins become ambiguous.
	if class == Update && nativeClaude(w) {
		if _, ok := claudeRead(w); ok {
			d.claudeWinner = w.EventKey
		}
	}
	return d, err
}

func (row Row) canFillCodexSettings(s model.CodexSettings) bool {
	// A contradictory copy cannot supply the other half of a setting pair.
	if row.CodexSpeedTier != "" && s.SpeedTier != "" && row.CodexSpeedTier != s.SpeedTier ||
		row.CodexReasoningEffort != "" && s.ReasoningEffort != "" && row.CodexReasoningEffort != s.ReasoningEffort {
		return false
	}
	return row.CodexSpeedTier == "" && s.SpeedTier != "" || row.CodexReasoningEffort == "" && s.ReasoningEffort != ""
}

func classifyRow(row Row, w EventWrite, byCopy bool) (WriteClass, error) {
	old, err := row.TokensParsed()
	if err != nil {
		return "", err
	}
	if w.App == model.ZCode {
		return classifyZCodeRow(row, w, old), nil
	}
	if w.App == model.AntigravityIDE {
		return classifyAntigravityIDERow(row, w), nil
	}
	if isQoderApp(w.App) {
		return classifyQoderRow(row, w, old), nil
	}
	rowTime := time.Unix(row.TsSeconds, row.TsNanos)
	if byCopy && rowTime.Equal(w.TS) && row.ModelRaw == w.ModelRaw && old == w.Tokens {
		return Unchanged, nil
	}
	shift := int64(w.Precedence) - row.OriginRank
	if rowContentEqual(row, w) {
		if shift > 0 {
			return Update, nil
		}
		return Unchanged, nil
	}
	if shift > 0 {
		return Update, nil
	}
	if shift < 0 {
		return Conflict, nil
	}
	if codexMirror(w) != nil && !nonempty(row.RecordID) {
		return Update, nil
	}
	if w.TS.Equal(rowTime) {
		order := w.Tokens.Total().Cmp(old.Total())
		if order > 0 || (order == 0 && w.EventKey >= row.EventKey) {
			return Update, nil
		}
	} else if w.TS.Before(rowTime) == (w.App == model.Codex) {
		return Update, nil
	}
	return Stale, nil
}

func rowContentEqual(row Row, w EventWrite) bool {
	t, err := row.TokensParsed()
	return err == nil && row.App == w.App.String() && row.TsSeconds == w.TS.Unix() && row.TsNanos == int64(w.TS.Nanosecond()) &&
		row.ModelRaw == w.ModelRaw && row.ModelIdentity == w.ModelIdentity && sameText(row.SessionID, w.SessionID) &&
		sameText(row.RecordID, w.RecordID) && sameText(row.ProjectKey, w.ProjectKey) && sameText(row.SessionInitialCwd, w.SessionInitialCWD) &&
		sameText(row.EventCwd, w.EventCWD) && t == w.Tokens
}

func (row Row) TokensParsed() (model.TokenCounts, error) {
	return parseRowTokens(row.InputTokens, row.OutputTokens, row.CacheWriteTokens, row.CacheReadTokens, row.CacheWrite5m, row.CacheWrite1h)
}

func parseRowTokens(input, output, write, read string, short, long *string) (model.TokenCounts, error) {
	var t model.TokenCounts
	for _, p := range []struct {
		raw    string
		target *uint64
	}{{input, &t.Input}, {output, &t.Output}, {write, &t.CacheWrite}, {read, &t.CacheRead}} {
		n, err := strconv.ParseUint(p.raw, 10, 64)
		if err != nil {
			return t, fmt.Errorf("无效的已存 token 数：%w", err)
		}
		*p.target = n
	}
	if (short == nil) != (long == nil) {
		return t, errors.New("已存缓存分档缺失")
	}
	if short != nil {
		var err error
		t.CacheWrite5m, err = strconv.ParseUint(*short, 10, 64)
		if err != nil {
			return t, err
		}
		t.CacheWrite1h, err = strconv.ParseUint(*long, 10, 64)
		if err != nil {
			return t, err
		}
		n, err := model.CheckedAddU64(t.CacheWrite5m, t.CacheWrite1h)
		if err != nil || n != t.CacheWrite {
			return t, errors.New("已存缓存分档与写总量不一致")
		}
		t.CacheWriteSplitKnown = true
	}
	return t, nil
}

func eventParams(id int64, w EventWrite, parserRev int64) sqlcgen.AddEventParams {
	t := w.Tokens
	p := sqlcgen.AddEventParams{ID: id, EventKey: w.EventKey, App: w.App.String(), TsSeconds: w.TS.Unix(), TsNanos: int64(w.TS.Nanosecond()),
		ModelRaw: w.ModelRaw, ModelIdentity: w.ModelIdentity, IdentityRevision: IdentityRevision, SessionID: w.SessionID, RecordID: w.RecordID,
		ProjectKey: w.ProjectKey, SessionInitialCwd: w.SessionInitialCWD, EventCwd: w.EventCWD,
		InputTokens: countText(t.Input), OutputTokens: countText(t.Output), CacheWriteTokens: countText(t.CacheWrite), CacheReadTokens: countText(t.CacheRead),
		OriginRank: int64(w.Precedence), ObservedAtUtc: timeutil.FormatTimestampUTC(w.ObservedAt), ObservedAtSeconds: w.ObservedAt.Unix(),
		ObservedAtNanos: int64(w.ObservedAt.Nanosecond()), ParserRevision: parserRev}
	p.CwdEvidence, p.SourceUpdatedMs = w.CWDEvidence, w.SourceUpdatedMS
	p.ObservedRequests = w.ObservedRequests
	p.RequestUsage = w.RequestUsage
	p.CodexSpeedTier, p.CodexReasoningEffort = w.CodexSettings.SpeedTier, w.CodexSettings.ReasoningEffort
	if w.ModelMissing {
		p.ModelMissing = 1
	}
	if t.CacheWriteSplitKnown {
		s, l := countText(t.CacheWrite5m), countText(t.CacheWrite1h)
		p.CacheWrite5m, p.CacheWrite1h = &s, &l
	}
	return p
}

func countText(n uint64) string { return strconv.FormatUint(n, 10) }

func highWater(ctx context.Context, q *sqlcgen.Queries) (int64, int64, error) {
	current, err := q.MaxEventID(ctx)
	if err != nil {
		return 0, 0, err
	}
	v, err := q.GetMeta(ctx, maxEventIDKey)
	if errors.Is(err, sql.ErrNoRows) {
		return max(current, 0), -1, nil
	}
	if err != nil {
		return 0, 0, err
	}
	meta, err := strconv.ParseInt(v, 10, 64)
	if err != nil || meta < 0 {
		return 0, 0, errors.New("历史库事件 ID 高水位无效")
	}
	return max(current, meta), meta, nil
}

func preserveHighWater(ctx context.Context, q *sqlcgen.Queries) error {
	next, prev, err := highWater(ctx, q)
	if err != nil || next == prev {
		return err
	}
	return q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: maxEventIDKey, Value: strconv.FormatInt(next, 10)})
}

func insertEvent(ctx context.Context, q *sqlcgen.Queries, w EventWrite) (int64, error) {
	n, _, err := highWater(ctx, q)
	if err != nil {
		return 0, err
	}
	if n == math.MaxInt64 {
		return 0, errors.New("历史库事件 ID 已耗尽")
	}
	id := n + 1
	if err := q.AddEvent(ctx, eventParams(id, w, ParserRevision)); err != nil {
		return 0, err
	}
	return id, q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: maxEventIDKey, Value: strconv.FormatInt(id, 10)})
}

func updateEvent(ctx context.Context, q *sqlcgen.Queries, id int64, w EventWrite, parserRev int64) error {
	return updateEventRow(ctx, q, Row(eventParams(id, w, parserRev)))
}

func updateEventRow(ctx context.Context, q *sqlcgen.Queries, p Row) error {
	return q.UpdateEvent(ctx, sqlcgen.UpdateEventParams{RequestUsage: p.RequestUsage, ObservedRequests: p.ObservedRequests, ModelMissing: p.ModelMissing, CwdEvidence: p.CwdEvidence, SourceUpdatedMs: p.SourceUpdatedMs, ID: p.ID, EventKey: p.EventKey, TsSeconds: p.TsSeconds, TsNanos: p.TsNanos,
		CodexSpeedTier: p.CodexSpeedTier, CodexReasoningEffort: p.CodexReasoningEffort,
		ModelRaw: p.ModelRaw, ModelIdentity: p.ModelIdentity, IdentityRevision: p.IdentityRevision, SessionID: p.SessionID, RecordID: p.RecordID,
		ProjectKey: p.ProjectKey, SessionInitialCwd: p.SessionInitialCwd, EventCwd: p.EventCwd, InputTokens: p.InputTokens, OutputTokens: p.OutputTokens,
		CacheWriteTokens: p.CacheWriteTokens, CacheReadTokens: p.CacheReadTokens, CacheWrite5m: p.CacheWrite5m, CacheWrite1h: p.CacheWrite1h,
		OriginRank: p.OriginRank, ObservedAtUtc: p.ObservedAtUtc, ObservedAtSeconds: p.ObservedAtSeconds, ObservedAtNanos: p.ObservedAtNanos,
		ParserRevision: p.ParserRevision})
}

func addOrigin(ctx context.Context, q *sqlcgen.Queries, id int64, o EventOrigin) (int64, error) {
	var cost *string
	if o.SourceCostUSD != nil {
		raw := o.SourceCostUSD.String()
		cost = &raw
	}
	var precision int64
	if o.TSPrecisionSeconds {
		precision = 1
	}
	return q.AddOrigin(ctx, sqlcgen.AddOriginParams{EventID: id, Kind: o.Kind, OriginKey: o.Key, App: o.App.String(), ImportRunID: o.ImportRunID,
		ParserRevision: o.ParserRevision, SourceModelRaw: o.SourceModelRaw, PricingModel: o.PricingModel, SourceCostUsd: cost, TsPrecisionSeconds: precision})
}
