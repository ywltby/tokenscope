// Package ccsimport stages explicit, one-shot CCS imports into TokenScope history.
package ccsimport

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const (
	LogicalSource     = "ccs"
	MaxStagedRequests = 500_000
	planTTL           = 10 * time.Minute
)

type PreviewOptions struct {
	// MaxSourceBytes is a required caller budget for the frozen main/WAL image.
	// It is independent of agent-source limits.
	MaxSourceBytes    int64
	AcceptanceRoot    string
	SourceDayTimezone string
	MaxStagedRows     int
}

type UnsupportedApp struct {
	App   string
	Count uint64
}

func (a UnsupportedApp) MarshalJSON() ([]byte, error) { return json.Marshal([2]any{a.App, a.Count}) }

type ImportPreview struct {
	PlanID                          string               `json:"plan_id"`
	LogicalSource                   string               `json:"logical_source"`
	SourcePath                      string               `json:"source_path"`
	SourceSchema                    string               `json:"source_schema"`
	SourceDayTimezone               string               `json:"source_day_timezone"`
	HistoryGeneration               uint64               `json:"history_generation"`
	GeneratedAt                     string               `json:"generated_at"`
	SnapshotStartedUTC              string               `json:"snapshot_started_utc"`
	ExpiresInSeconds                uint64               `json:"expires_in_seconds"`
	RequestsTotal                   uint64               `json:"requests_total"`
	RequestsImportable              uint64               `json:"requests_importable"`
	RequestsSkippedOtherApp         uint64               `json:"requests_skipped_other_app"`
	RequestsSkippedDuplicateOfProxy uint64               `json:"requests_skipped_duplicate_of_proxy"`
	RequestsRejected                uint64               `json:"requests_rejected"`
	RejectedReasons                 []string             `json:"rejected_reasons"`
	WouldInsert                     uint64               `json:"would_insert"`
	WouldUpdate                     uint64               `json:"would_update"`
	WouldCorrect                    uint64               `json:"would_correct"`
	WouldIncreaseTokens             model.BigTokenCounts `json:"would_increase_tokens"`
	WouldDecreaseTokens             model.BigTokenCounts `json:"would_decrease_tokens"`
	WouldMerge                      uint64               `json:"would_merge"`
	WouldRemoveTokens               model.BigTokenCounts `json:"would_remove_tokens"`
	WouldUnchanged                  uint64               `json:"would_unchanged"`
	WouldConflict                   uint64               `json:"would_conflict"`
	WouldStale                      uint64               `json:"would_stale"`
	WouldOverlap                    uint64               `json:"would_overlap"`
	OverlapUnresolved               bool                 `json:"overlap_unresolved"`
	OverlapExamples                 []string             `json:"overlap_examples"`
	NetNewTokens                    model.BigTokenCounts `json:"net_new_tokens"`
	RollupsTotal                    uint64               `json:"rollups_total"`
	RollupsNew                      uint64               `json:"rollups_new"`
	RollupsUnchanged                uint64               `json:"rollups_unchanged"`
	RollupsConflicting              uint64               `json:"rollups_conflicting"`
	RollupsRejected                 uint64               `json:"rollups_rejected"`
	UnsupportedApps                 []UnsupportedApp     `json:"unsupported_apps"`
	RecordsWithoutProject           uint64               `json:"records_without_project"`
}

type ImportReport struct {
	RunID              int64                `json:"run_id"`
	LogicalSource      string               `json:"logical_source"`
	RequestsInserted   uint64               `json:"requests_inserted"`
	RequestsUpdated    uint64               `json:"requests_updated"`
	RequestsCorrected  uint64               `json:"requests_corrected"`
	IncreasedTokens    model.BigTokenCounts `json:"increased_tokens"`
	DecreasedTokens    model.BigTokenCounts `json:"decreased_tokens"`
	RequestsMerged     uint64               `json:"requests_merged"`
	RemovedTokens      model.BigTokenCounts `json:"removed_tokens"`
	RequestsUnchanged  uint64               `json:"requests_unchanged"`
	RequestsConflicted uint64               `json:"requests_conflicted"`
	RequestsStale      uint64               `json:"requests_stale"`
	RequestsOverlap    uint64               `json:"requests_overlap"`
	RollupsSnapshotted uint64               `json:"rollups_snapshotted"`
	RollupsConflicted  uint64               `json:"rollups_conflicted"`
	NetNewTokens       model.BigTokenCounts `json:"net_new_tokens"`
	GenerationAfter    uint64               `json:"generation_after"`
}

type importPlan struct {
	path, schema, started string
	generation, overlaps  uint64
	writes                []history.EventWrite
	rollups               []history.DailyRollupWrite
	created               time.Time
}

// Importer owns preview plans for one application history, never the source DB.
type Importer struct {
	history *history.DB
	now     func() time.Time
	seq     atomic.Uint64
	mu      sync.Mutex
	plans   map[string]importPlan
}

func NewImporter(db *history.DB) *Importer {
	return NewImporterWithClock(db, time.Now)
}

// NewImporterWithClock freezes source snapshot and preview time for offline
// replay. The standard constructor uses the process clock.
func NewImporterWithClock(db *history.DB, clock func() time.Time) *Importer {
	if clock == nil {
		clock = time.Now
	}
	return &Importer{history: db, now: clock, plans: make(map[string]importPlan)}
}

func (i *Importer) newPlanID() (string, error) {
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", fmt.Errorf("预览身份随机源不可用: %w", err)
	}
	return "ccs-" + hex.EncodeToString(entropy[:]) + "-" + strconv.FormatUint(i.seq.Add(1)-1, 10), nil
}

// Preview opens exactly one read-only frozen source. Nothing is written to
// history, and only the independent staged records survive closing the source.
func (i *Importer) Preview(ctx context.Context, path string, opts PreviewOptions) (ImportPreview, error) {
	if i == nil || i.history == nil {
		return ImportPreview{}, errors.New("CCS 导入缺少已打开的历史库")
	}
	limit := opts.MaxStagedRows
	if limit == 0 {
		limit = MaxStagedRequests
	}
	if limit < 0 || limit > MaxStagedRequests {
		return ImportPreview{}, errors.New("无效的 CCS 暂存行数上限")
	}
	reader, err := OpenReader(ctx, path, opts.AcceptanceRoot, opts.MaxSourceBytes, i.now())
	if err != nil {
		return ImportPreview{}, err
	}
	defer reader.Close()
	schema, err := reader.Schema(ctx)
	if err != nil {
		return ImportPreview{}, err
	}
	switch {
	case !schema.RequestsTable:
		return ImportPreview{}, errors.New("来源库缺少 proxy_request_logs 表：不支持该 CCS 数据版本")
	case !schema.RollupsTable:
		return ImportPreview{}, errors.New("来源库缺少 usage_daily_rollups 表：不支持该 CCS 数据版本")
	case len(schema.MissingColumns) > 0:
		return ImportPreview{}, fmt.Errorf("来源库缺少必需列：%s（不支持该 CCS 数据版本）", strings.Join(schema.MissingColumns, ", "))
	}
	requests, err := reader.ReadRequests(ctx, limit)
	if err != nil {
		return ImportPreview{}, err
	}
	rollups, err := reader.ReadRollups(ctx, limit)
	if err != nil {
		return ImportPreview{}, err
	}
	if err := reader.Close(); err != nil {
		return ImportPreview{}, err
	}
	p := ImportPreview{
		LogicalSource: LogicalSource, SourcePath: reader.Path(), SourceSchema: fmt.Sprintf("ccs-user-version-%d", schema.UserVersion),
		SourceDayTimezone: opts.SourceDayTimezone, GeneratedAt: timeutil.FormatTimestampUTC(i.now()),
		SnapshotStartedUTC: timeutil.FormatTimestampUTC(reader.SnapshotStartedUTC()), ExpiresInSeconds: uint64(planTTL / time.Second),
		RequestsTotal: uint64(len(requests)), RollupsTotal: uint64(len(rollups)),
		RejectedReasons: []string{}, OverlapExamples: []string{}, UnsupportedApps: []UnsupportedApp{},
	}
	snap, err := i.history.ReadSnapshot(ctx)
	if err != nil {
		return ImportPreview{}, err
	}
	defer snap.Close()
	writes, err := stageRequests(ctx, snap, &p, requests)
	if err != nil {
		return ImportPreview{}, err
	}
	rw := collectRollupWrites(&p, rollups)
	classes, err := snap.ClassifyImport(ctx, writes, rw)
	if err != nil {
		return ImportPreview{}, err
	}
	classifyPreview(&p, writes, classes)
	if err := ctx.Err(); err != nil {
		return ImportPreview{}, err
	}
	p.PlanID, err = i.newPlanID()
	if err != nil {
		return ImportPreview{}, err
	}
	created := i.now()
	i.mu.Lock()
	defer i.mu.Unlock()
	for id, plan := range i.plans {
		if created.Sub(plan.created) > planTTL {
			delete(i.plans, id)
		}
	}
	i.plans[p.PlanID] = importPlan{
		path: p.SourcePath, schema: p.SourceSchema, started: p.SnapshotStartedUTC, generation: p.HistoryGeneration, overlaps: p.WouldOverlap,
		writes: writes, rollups: rw, created: created,
	}
	return p, nil
}

func stageRequests(ctx context.Context, snap *history.ReadSnapshot, p *ImportPreview, rows []RawRequest) ([]history.EventWrite, error) {
	unsupported := make(map[string]uint64)
	var writes []history.EventWrite
	// Only validated rows participate in matching. Keep source order for
	// diagnostics and for otherwise indistinguishable proxy candidates.
	valid := make([]int, 0, len(rows))
	for n := range rows {
		row := &rows[n]
		app, ok := mapApp(row.AppType)
		if !ok {
			unsupported[row.AppType]++
			p.RequestsSkippedOtherApp++
			continue
		}
		w, err := requestWrite(app, row, LogicalSource)
		if err == nil {
			err = history.ValidateEventWrite(w)
		}
		if err != nil {
			p.RequestsRejected++
			if len(p.RejectedReasons) < 20 {
				p.RejectedReasons = append(p.RejectedReasons, err.Error())
			}
			continue
		}
		valid = append(valid, n)
		writes = append(writes, w)
	}
	index, err := matchProxyRows(ctx, snap, rows, valid)
	if err != nil {
		return nil, err
	}
	// Keep the exact skipped observation for a historical merge or spelling upgrade.
	// Copy it before compacting, even when the donor precedes the proxy.
	for i, n := range valid {
		writes[i].ProxySplit = index.splits[n]
		writes[i].RequireProxyDeclaration = index.legacyGroups[n]
		if s, ok := index.session[n]; ok && (s.legacy || len(index.inherited[n]) == 1) {
			donor := writes[s.write]
			if len(index.inherited[n]) == 1 && writes[i].RequestSettings.ReasoningEffort == "" {
				writes[i].RequestSettings.ReasoningEffort = donor.RequestSettings.ReasoningEffort
			}
			writes[i].CCSSession = &donor
			writes[i].PreviousProxy = s.previous
		}
	}
	kept := writes[:0]
	for i, n := range valid {
		if index.isDuplicateSessionRow(n) {
			p.RequestsSkippedDuplicateOfProxy++
			continue
		}
		index.inheritAliases(n, &writes[i])
		kept = append(kept, writes[i])
	}
	clear(writes[len(kept):])
	writes = kept
	p.RequestsImportable = uint64(len(writes))
	p.RecordsWithoutProject = p.RequestsImportable
	for app, n := range unsupported {
		p.UnsupportedApps = append(p.UnsupportedApps, UnsupportedApp{app, n})
	}
	sort.Slice(p.UnsupportedApps, func(a, b int) bool { return p.UnsupportedApps[a].App < p.UnsupportedApps[b].App })
	return writes, nil
}

func collectRollupWrites(p *ImportPreview, rows []RawRollup) []history.DailyRollupWrite {
	var writes []history.DailyRollupWrite
	for _, row := range rows {
		app, ok := mapApp(row.AppType)
		if !ok {
			p.RollupsRejected++
			continue
		}
		w, err := rollupWrite(app, row, p.SourceDayTimezone)
		if err != nil {
			p.RollupsRejected++
			continue
		}
		writes = append(writes, w)
	}
	return writes
}

func rollupWrite(app model.AgentKind, raw RawRollup, zone string) (history.DailyRollupWrite, error) {
	var w history.DailyRollupWrite
	if strings.TrimSpace(raw.Date) == "" || raw.RequestCount < 0 {
		return w, fmt.Errorf("日汇总日期或请求数非法（%s）", raw.Date)
	}
	label, err := rawAppLabel(app)
	if err != nil {
		return w, err
	}
	input, err := nonNegative(raw.InputTokens, "input_tokens", raw.Date)
	if err != nil {
		return w, err
	}
	output, err := nonNegative(raw.OutputTokens, "output_tokens", raw.Date)
	if err != nil {
		return w, err
	}
	read, err := nonNegative(raw.CacheReadTokens, "cache_read_tokens", raw.Date)
	if err != nil {
		return w, err
	}
	write, err := nonNegative(raw.CacheCreationTokens, "cache_creation_tokens", raw.Date)
	if err != nil {
		return w, err
	}
	w = history.DailyRollupWrite{
		LogicalSource: LogicalSource, Day: raw.Date, SourceTZ: zone, App: app, ProviderID: raw.ProviderID, Model: raw.Model, RequestModel: raw.RequestModel,
		RequestCount: uint64(raw.RequestCount), InputSemantics: inputTokenSemanticsFresh, SourceCostUSD: parseSourceCost(raw.TotalCostUSD),
		Tokens: model.TokenCounts{Input: freshInput(label, raw.InputTokenSemantics, input, read, write), Output: output, CacheRead: read, CacheWrite: write},
	}
	if raw.PricingModel != nil {
		w.PricingModel = *raw.PricingModel
	}
	return w, nil
}

func classifyPreview(p *ImportPreview, writes []history.EventWrite, classes history.ImportClasses) {
	p.HistoryGeneration = classes.Generation
	p.WouldMerge, p.WouldRemoveTokens = classes.Merged, classes.RemovedTokens
	p.WouldCorrect, p.WouldIncreaseTokens, p.WouldDecreaseTokens = classes.Corrected, classes.IncreasedTokens, classes.DecreasedTokens
	for n, class := range classes.Events {
		w := &writes[n]
		switch class {
		case history.Insert:
			p.WouldInsert++
			p.NetNewTokens = p.NetNewTokens.AddCounts(w.Tokens)
		case history.Update:
			p.WouldUpdate++
		case history.Unchanged:
			p.WouldUnchanged++
		case history.Conflict:
			p.WouldConflict++
		case history.Stale:
			p.WouldStale++
		case history.OverlapCandidate:
			p.WouldOverlap++
			if label, err := rawAppLabel(w.App); err == nil && len(p.OverlapExamples) < 5 {
				p.OverlapExamples = append(p.OverlapExamples, fmt.Sprintf("%s / %s / %s / %s", label, w.ModelRaw, timeutil.FormatTimestampUTC(w.TS), w.Tokens.Total()))
			}
		}
	}
	p.OverlapUnresolved = p.WouldOverlap > 0
	for _, class := range classes.Rollups {
		switch class {
		case history.RollupNew:
			p.RollupsNew++
		case history.RollupUnchanged:
			p.RollupsUnchanged++
		case history.RollupConflicting:
			p.RollupsConflicting++
		}
	}
}

func (i *Importer) take(id string) (importPlan, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	p, ok := i.plans[id]
	delete(i.plans, id)
	return p, ok
}

// Commit consumes the plan even when validation or the database commit fails.
func (i *Importer) Commit(ctx context.Context, planID string, policy history.RollupConflictPolicy, allowOverlap bool) (ImportReport, error) {
	p, ok := i.take(planID)
	if !ok {
		return ImportReport{}, errors.New("导入计划不存在或已被提交（请重新预览）")
	}
	if i.now().Sub(p.created) > planTTL {
		return ImportReport{}, fmt.Errorf("导入预览已过期（超过 %d 分钟），请重新预览", planTTL/time.Minute)
	}
	if p.overlaps > 0 && !allowOverlap {
		return ImportReport{}, fmt.Errorf("有 %d 条来源记录与本地已有请求时间/用量相同但缺少可证实身份（重叠候选）：默认不导入以免重复计费。确认这些是不同请求时可选择「按新增导入」后重新提交。", p.overlaps)
	}
	run := history.ImportRunRecord{
		LogicalSource: LogicalSource, SourcePath: p.path, SourceSchema: p.schema, StartedUTC: p.started, Status: "committed",
		ImportRevision: history.ImportRunRevisionDecimalCost,
	}
	out, err := i.history.ApplyImportBatch(ctx, p.writes, p.rollups, policy, run, &p.generation)
	if err != nil {
		return ImportReport{}, err
	}
	return ImportReport{
		RunID: out.RunID, LogicalSource: LogicalSource, RequestsInserted: out.Events.Inserted, RequestsUpdated: out.Events.Updated,
		RequestsMerged: out.Events.Merged, RemovedTokens: out.Events.RemovedTokens,
		RequestsCorrected: out.Events.Corrected, IncreasedTokens: out.Events.IncreasedTokens, DecreasedTokens: out.Events.DecreasedTokens,
		RequestsUnchanged: out.Events.Unchanged, RequestsConflicted: out.Events.Conflicts, RequestsStale: out.Events.Stale,
		RequestsOverlap: out.Events.OverlapCandidates, RollupsSnapshotted: out.Rollups.Inserted + out.Rollups.Replaced,
		RollupsConflicted: out.Rollups.Conflicted, NetNewTokens: out.Events.InsertedTokens, GenerationAfter: out.GenerationAfter,
	}, nil
}

func (i *Importer) Discard(planID string) bool {
	_, ok := i.take(planID)
	return ok
}
