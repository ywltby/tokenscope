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
)

const (
	ImportRunRevisionSnapshotBoundary = 2
	ImportRunRevisionDecimalCost      = 3
)

// DailyRollupWrite is one source snapshot. SourceTZ is a hypothesis about
// where the day starts, not part of the CCS primary key.
type DailyRollupWrite struct {
	LogicalSource  string
	Day            string
	SourceTZ       string
	App            model.AgentKind
	ProviderID     string
	Model          string
	RequestModel   string
	PricingModel   string
	RequestCount   uint64
	Tokens         model.TokenCounts
	InputSemantics int64
	SourceCostUSD  *decimal.Decimal
	Revision       int64
}

type RollupClass string

const (
	RollupNew         RollupClass = "new"
	RollupUnchanged   RollupClass = "unchanged"
	RollupConflicting RollupClass = "conflicting"
)

type RollupConflictPolicy int

const (
	KeepExisting RollupConflictPolicy = iota
	TakeSource
)

type RollupSummary struct {
	Inserted   uint64
	Unchanged  uint64
	Replaced   uint64
	Conflicted uint64
}

type ImportRunRecord struct {
	LogicalSource  string
	SourcePath     string
	SourceSchema   string
	StartedUTC     string
	Status         string
	Detail         *string
	ImportRevision int64
}

type RollupImportOutcome struct {
	RunID           int64
	Rollups         RollupSummary
	GenerationAfter uint64
}

type StoredRollup struct {
	DailyRollupWrite
	ImportAt      *time.Time
	BoundaryKnown bool
}

type rollupCostMatch int

const (
	rollupCostDifferent rollupCostMatch = iota
	rollupCostSame
	rollupCostRepairLegacyPrecision
)

type rollupPrecisionMarker struct {
	key       string
	scope     string
	confirmed bool
}

func (h *DB) ClassifyRollup(ctx context.Context, r DailyRollupWrite) (RollupClass, error) {
	return classifyRollup(ctx, sqlcgen.New(h.db), r)
}

func classifyRollup(ctx context.Context, q *sqlcgen.Queries, r DailyRollupWrite) (RollupClass, error) {
	existing, err := q.GetRollupSnapshot(ctx, rollupIdentity(r))
	if errors.Is(err, sql.ErrNoRows) {
		return RollupNew, nil
	}
	if err != nil {
		return "", err
	}
	marker, err := loadRollupPrecisionMarker(ctx, q, existing, r)
	if err != nil {
		return "", err
	}
	if sameRollupUsage(existing, r) && compareRollupCost(existing.SourceCostUsd, r.SourceCostUSD, marker) != rollupCostDifferent {
		return RollupUnchanged, nil
	}
	return RollupConflicting, nil
}

// ApplyRollupImport records an audited, rollup-only import.
func (h *DB) ApplyRollupImport(ctx context.Context, rows []DailyRollupWrite, policy RollupConflictPolicy, run ImportRunRecord, expectedGeneration *uint64) (RollupImportOutcome, error) {
	out, err := h.ApplyImportBatch(ctx, nil, rows, policy, run, expectedGeneration)
	return RollupImportOutcome{RunID: out.RunID, Rollups: out.Rollups, GenerationAfter: out.GenerationAfter}, err
}

type ImportOutcome struct {
	RunID           int64
	Events          WriteSummary
	Rollups         RollupSummary
	GenerationAfter uint64
}

// ApplyImportBatch commits requests, rollups and their shared audit together.
// Acknowledging a preview generation and attaching audit IDs happen only
// inside this transaction. Existing facts keep their original event identity.
func (h *DB) ApplyImportBatch(ctx context.Context, writes []EventWrite, rows []DailyRollupWrite, policy RollupConflictPolicy, run ImportRunRecord, expectedGeneration *uint64) (ImportOutcome, error) {
	if policy != KeepExisting && policy != TakeSource {
		return ImportOutcome{}, errors.New("unknown CCS rollup conflict policy")
	}
	moves, err := collectProxyMoves(writes)
	if err != nil {
		return ImportOutcome{}, err
	}
	plan, err := h.planProxyReimports(ctx, writes, moves)
	if err != nil {
		return ImportOutcome{}, err
	}
	if len(plan) > 0 {
		if err := h.backupBeforeCorrection(ctx); err != nil {
			return ImportOutcome{}, err
		}
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return ImportOutcome{}, err
	}
	defer tx.Rollback()
	q := sqlcgen.New(h.db).WithTx(tx)
	generation, err := readGeneration(ctx, q)
	if err != nil {
		return ImportOutcome{}, err
	}
	if expectedGeneration != nil && *expectedGeneration != generation {
		return ImportOutcome{}, fmt.Errorf("历史库在本次预览之后发生了变化（generation %d → %d），请重新预览后再提交", *expectedGeneration, generation)
	}

	if len(plan) > 0 {
		if err := verifyProxyClaims(ctx, q, writes); err != nil {
			return ImportOutcome{}, err
		}
	}
	committed := h.utcNow()
	runID, err := q.InsertImportRun(ctx, sqlcgen.InsertImportRunParams{
		LogicalSource: run.LogicalSource,
		SourcePath:    run.SourcePath, SourceSchema: run.SourceSchema,
		StartedUtc: run.StartedUTC, CommittedUtc: &committed,
		Status: run.Status, Detail: run.Detail, ImportRevision: run.ImportRevision,
	})
	if err != nil {
		return ImportOutcome{}, err
	}

	events := WriteSummary{ImportCorrections: moves.corrections(writes)}
	var eventsChanged bool
	if err := moves.release(ctx, q); err != nil {
		return ImportOutcome{}, err
	}
	for i := range plan {
		w := writes[i]
		if d := w.declaration; d != nil && w.EventKey == d.declared.EventKey {
			if err := d.apply(ctx, q, runID, &events); err != nil {
				return ImportOutcome{}, err
			}
			eventsChanged = true
		}
		if p := w.cacheRepair; p != nil {
			if err := updateEventRow(ctx, q, simulateImportRow(p.sender.ID, w.EventKey, w)); err != nil {
				return ImportOutcome{}, err
			}
			eventsChanged = true
		}
		if split := w.ProxySplit; split != nil && w.EventKey == split.first.EventKey {
			if err := split.apply(ctx, q, &events); err != nil {
				return ImportOutcome{}, err
			}
			eventsChanged = true
		}
	}
	applyRequest := func(i int) error {
		w := writes[i]
		if d := w.declaration; d != nil && w.EventKey == d.declared.EventKey {
			return nil
		}
		w.declaration = nil
		w.ProxySplit = nil // The transaction already has the projected rows.
		if needsAliasReview(w) {
			_, _, u, err := moves.reviewImport(ctx, q, w, false)
			if err != nil {
				return err
			}
			if u != plan[i] {
				return errNeedsCorrectionBackup
			}
			if u.alias.EventID != 0 {
				if err := u.apply(ctx, q, &events); err != nil {
					return err
				}
				eventsChanged = true
			}
		}
		// Work on a per-row copy so overlapping preview objects cannot have
		// their origin metadata changed, including on rollback.
		w.Origins = append([]EventOrigin(nil), w.Origins...)
		for j := range w.Origins {
			if w.Origins[j].ImportRunID == nil {
				w.Origins[j].ImportRunID = &runID
			}
		}
		changed, err := writeEventsInTx(ctx, q, []EventWrite{w}, generation, false, &events)
		eventsChanged = eventsChanged || changed
		if err == nil && w.PreviousProxy != nil && len(w.PreviousProxy.sessionKeys) != 0 {
			return w.PreviousProxy.transferSession(ctx, q, w)
		}
		return err
	}
	// A vacated proxy may be merged with an independently collected
	// terminal. Move its outgoing alias and native positions first.
	var deferred []int
	for i := range writes {
		u := plan[i]
		if u.mergeFrom != 0 && (moves[u.mergeFrom] != nil || moves[u.alias.EventID] != nil) {
			deferred = append(deferred, i)
			continue
		}
		if err := applyRequest(i); err != nil {
			return ImportOutcome{}, err
		}
	}
	if err := moves.restore(ctx, q); err != nil {
		return ImportOutcome{}, err
	}
	for _, i := range deferred {
		if err := applyRequest(i); err != nil {
			return ImportOutcome{}, err
		}
	}
	summary, changed, err := writeRollupsInTx(ctx, q, rows, policy, runID)
	if err != nil {
		return ImportOutcome{}, err
	}
	net := events.InsertedTokens
	if err := q.FinishImportRun(ctx, sqlcgen.FinishImportRunParams{
		ID: runID, RollupsSnapshotted: int64(summary.Inserted + summary.Replaced),
		RollupsConflicted: int64(summary.Conflicted), RequestsInserted: int64(events.Inserted),
		RequestsUpdated: int64(events.Updated), RequestsUnchanged: int64(events.Unchanged),
		RequestsConflicted: int64(events.Conflicts), RequestsStale: int64(events.Stale),
		NetInputTokens: net.Input.String(), NetOutputTokens: net.Output.String(),
		NetCacheWriteTokens: net.CacheWrite.String(), NetCacheReadTokens: net.CacheRead.String(),
	}); err != nil {
		return ImportOutcome{}, err
	}
	// Even a no-op repeats the import audit, but does not invalidate current
	// query snapshots unless a rollup or a one-time precision marker changed.
	if changed || eventsChanged {
		if generation == math.MaxUint64 {
			return ImportOutcome{}, errors.New("history generation overflow")
		}
		if err := bumpGeneration(ctx, q); err != nil {
			return ImportOutcome{}, err
		}
		generation++
	}
	if err := tx.Commit(); err != nil {
		return ImportOutcome{}, err
	}
	return ImportOutcome{RunID: runID, Events: events, Rollups: summary, GenerationAfter: generation}, nil
}

func writeRollupsInTx(ctx context.Context, q *sqlcgen.Queries, rows []DailyRollupWrite, policy RollupConflictPolicy, runID int64) (RollupSummary, bool, error) {
	var summary RollupSummary
	changed := false
	for _, r := range rows {
		if r.RequestCount == 0 && r.Tokens.Input|r.Tokens.Output|r.Tokens.CacheWrite|r.Tokens.CacheRead == 0 {
			continue
		}
		if r.RequestCount > math.MaxInt64 {
			return RollupSummary{}, false, errors.New("daily rollup request count exceeds SQLite INTEGER")
		}
		existing, err := q.GetRollupSnapshot(ctx, rollupIdentity(r))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err := q.InsertRollup(ctx, sqlcgen.InsertRollupParams{
				LogicalSource: r.LogicalSource, Day: r.Day, SourceTz: r.SourceTZ, App: r.App.String(),
				ProviderID: r.ProviderID, Model: r.Model, RequestModel: r.RequestModel, PricingModel: r.PricingModel,
				RequestCount: int64(r.RequestCount), InputTokens: strconv.FormatUint(r.Tokens.Input, 10),
				OutputTokens: strconv.FormatUint(r.Tokens.Output, 10), CacheWriteTokens: strconv.FormatUint(r.Tokens.CacheWrite, 10),
				CacheReadTokens: strconv.FormatUint(r.Tokens.CacheRead, 10), InputSemantics: r.InputSemantics,
				SourceCostUsd: rollupCostText(r.SourceCostUSD), ImportRunID: &runID, Revision: r.Revision,
			}); err != nil {
				return RollupSummary{}, false, err
			}
			summary.Inserted++
			changed = true
			continue
		case err != nil:
			return RollupSummary{}, false, err
		}

		marker, err := loadRollupPrecisionMarker(ctx, q, existing, r)
		if err != nil {
			return RollupSummary{}, false, err
		}
		cost := compareRollupCost(existing.SourceCostUsd, r.SourceCostUSD, marker)
		if sameRollupUsage(existing, r) && cost != rollupCostDifferent {
			switch {
			case cost == rollupCostRepairLegacyPrecision:
				err = q.RestoreRollupPrecision(ctx, sqlcgen.RestoreRollupPrecisionParams{
					ID: existing.ID, SourceCostUsd: rollupCostText(r.SourceCostUSD), SourceTz: r.SourceTZ,
				})
				changed = true
			case existing.SourceTz != r.SourceTZ:
				err = q.UpdateRollupTimezone(ctx, sqlcgen.UpdateRollupTimezoneParams{ID: existing.ID, SourceTz: r.SourceTZ})
				changed = true
			}
			if err != nil {
				return RollupSummary{}, false, err
			}
			if marker != nil && !marker.confirmed && r.SourceCostUSD != nil {
				if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: marker.key, Value: marker.scope}); err != nil {
					return RollupSummary{}, false, err
				}
				changed = true
			}
			// Neither a cost repair nor metadata changes replace this row's
			// original import association or its coverage boundary.
			summary.Unchanged++
			continue
		}

		if r.Revision <= 0 && policy != TakeSource {
			summary.Conflicted++
			continue
		}
		if marker != nil {
			if err := q.DeleteRollupPrecisionMarker(ctx, marker.key); err != nil {
				return RollupSummary{}, false, err
			}
		}
		if err := q.ReplaceRollup(ctx, sqlcgen.ReplaceRollupParams{
			ID: existing.ID, RequestCount: int64(r.RequestCount), InputTokens: strconv.FormatUint(r.Tokens.Input, 10),
			OutputTokens: strconv.FormatUint(r.Tokens.Output, 10), CacheWriteTokens: strconv.FormatUint(r.Tokens.CacheWrite, 10),
			CacheReadTokens: strconv.FormatUint(r.Tokens.CacheRead, 10), InputSemantics: r.InputSemantics,
			SourceCostUsd: rollupCostText(r.SourceCostUSD), Revision: r.Revision, SourceTz: r.SourceTZ, ImportRunID: &runID,
		}); err != nil {
			return RollupSummary{}, false, err
		}
		summary.Replaced++
		changed = true
	}
	return summary, changed, nil
}

func rollupIdentity(r DailyRollupWrite) sqlcgen.GetRollupSnapshotParams {
	return sqlcgen.GetRollupSnapshotParams{
		LogicalSource: r.LogicalSource, Day: r.Day, App: r.App.String(), ProviderID: r.ProviderID,
		Model: r.Model, RequestModel: r.RequestModel, PricingModel: r.PricingModel,
	}
}

func sameRollupUsage(found sqlcgen.GetRollupSnapshotRow, r DailyRollupWrite) bool {
	return found.RequestCount >= 0 && uint64(found.RequestCount) == r.RequestCount &&
		found.InputTokens == strconv.FormatUint(r.Tokens.Input, 10) &&
		found.OutputTokens == strconv.FormatUint(r.Tokens.Output, 10) &&
		found.CacheWriteTokens == strconv.FormatUint(r.Tokens.CacheWrite, 10) &&
		found.CacheReadTokens == strconv.FormatUint(r.Tokens.CacheRead, 10)
}

func compareRollupCost(raw *string, incoming *decimal.Decimal, marker *rollupPrecisionMarker) rollupCostMatch {
	if raw == nil && incoming == nil {
		return rollupCostSame
	}
	if raw == nil || incoming == nil {
		return rollupCostDifferent
	}
	if parsed, err := decimal.ParseStored(strings.TrimSpace(*raw)); err == nil && parsed.Cmp(*incoming) == 0 {
		return rollupCostSame
	}
	if marker != nil && !marker.confirmed {
		if rounded, ok := incoming.ToLegacyF64String(); ok && rounded == *raw {
			return rollupCostRepairLegacyPrecision
		}
	}
	return rollupCostDifferent
}

func loadRollupPrecisionMarker(ctx context.Context, q *sqlcgen.Queries, existing sqlcgen.GetRollupSnapshotRow, r DailyRollupWrite) (*rollupPrecisionMarker, error) {
	if existing.JoinedRunID == nil || existing.JoinedImportRevision == nil ||
		*existing.JoinedImportRevision < 1 || *existing.JoinedImportRevision >= ImportRunRevisionDecimalCost {
		return nil, nil
	}
	key := fmt.Sprintf("ccs_rollup_cost_exact:%d:%d", existing.ID, *existing.JoinedRunID)
	scope := exactRollupScope(r, existing.Revision)
	value, err := q.GetMeta(ctx, key)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return &rollupPrecisionMarker{key: key, scope: scope, confirmed: err == nil && value == scope}, nil
}

// The marker is a byte-for-byte comparison with v0.11.0's serde_json string,
// including literal Unicode line separators and <>&. Go's default JSON
// encoders escape at least one of these even with HTML escapes disabled.
func exactRollupScope(r DailyRollupWrite, revision int64) string {
	var b strings.Builder
	b.WriteByte('[')
	for _, value := range []string{r.LogicalSource, r.Day, r.App.String(), r.ProviderID, r.Model, r.RequestModel, r.PricingModel} {
		b.WriteByte('"')
		for _, ch := range value {
			switch ch {
			case '\\', '"':
				b.WriteByte('\\')
				b.WriteRune(ch)
			case '\b':
				b.WriteString(`\b`)
			case '\t':
				b.WriteString(`\t`)
			case '\n':
				b.WriteString(`\n`)
			case '\f':
				b.WriteString(`\f`)
			case '\r':
				b.WriteString(`\r`)
			default:
				if ch < 0x20 {
					const hex = "0123456789abcdef"
					b.WriteString(`\u00`)
					b.WriteByte(hex[ch>>4])
					b.WriteByte(hex[ch&0xf])
				} else {
					b.WriteRune(ch)
				}
			}
		}
		b.WriteString(`",`)
	}
	b.WriteString(strconv.FormatInt(revision, 10))
	b.WriteByte(']')
	return b.String()
}

func rollupCostText(value *decimal.Decimal) *string {
	if value == nil {
		return nil
	}
	raw := value.String()
	return &raw
}

func (h *DB) DailyRollups(ctx context.Context, app *model.AgentKind) ([]StoredRollup, error) {
	if app != nil && *app != model.ClaudeCode {
		return []StoredRollup{}, nil
	}
	return listStatsRollups(ctx, sqlcgen.New(h.db))
}

func listStatsRollups(ctx context.Context, q *sqlcgen.Queries) ([]StoredRollup, error) {
	rows, err := q.ListStatsRollups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]StoredRollup, 0, len(rows))
	for _, row := range rows {
		app, err := model.ParseAgentKind(row.App)
		if err != nil {
			return nil, err
		}
		var tokens [4]uint64
		for i, raw := range []string{row.InputTokens, row.OutputTokens, row.CacheWriteTokens, row.CacheReadTokens} {
			value, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid CCS rollup token bucket: %w", err)
			}
			tokens[i] = value
		}
		var cost *decimal.Decimal
		if row.SourceCostUsd != nil {
			if parsed, err := decimal.ParseStored(strings.TrimSpace(*row.SourceCostUsd)); err == nil {
				cost = &parsed
			}
		}
		var at *time.Time
		start := row.ImportStartedUtc
		if start == nil || *start == "" {
			start = row.ImportCommittedUtc
		}
		if start != nil {
			if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*start)); err == nil {
				at = &parsed
			}
		}
		out = append(out, StoredRollup{DailyRollupWrite: DailyRollupWrite{
			LogicalSource: row.LogicalSource, Day: row.Day, SourceTZ: row.SourceTz, App: app,
			ProviderID: row.ProviderID, Model: row.Model, RequestModel: row.RequestModel, PricingModel: row.PricingModel,
			RequestCount:   uint64(max(row.RequestCount, 0)),
			Tokens:         model.TokenCounts{Input: tokens[0], Output: tokens[1], CacheWrite: tokens[2], CacheRead: tokens[3]},
			InputSemantics: row.InputSemantics, SourceCostUSD: cost,
		}, ImportAt: at, BoundaryKnown: row.JoinedImportRevision != nil && *row.JoinedImportRevision >= ImportRunRevisionSnapshotBoundary})
	}
	return out, nil
}
