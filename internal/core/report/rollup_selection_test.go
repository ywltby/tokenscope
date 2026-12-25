package report

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const rollupTestDay = "2026-05-11"

func rollupTestInstant(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := timeutil.ParseTimestamp(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func rollupTestRange(t *testing.T, options timeutil.QueryRangeOptions, loc *time.Location) timeutil.QueryRange {
	t.Helper()
	r, err := timeutil.ResolveQueryRange(options, rollupTestInstant(t, "2026-05-12T10:00:00Z"), loc)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func rollupTestEvent(key, raw, identity string, at time.Time, input, output uint64) history.EventWrite {
	return history.EventWrite{EventKey: key, App: model.ClaudeCode, TS: at, ObservedAt: at,
		ModelRaw: raw, ModelIdentity: identity, Tokens: model.TokenCounts{Input: input, Output: output},
		Precedence: history.NativeLog}
}

func rollupTestRow(provider, raw, zone string, count, input, output uint64, at *time.Time, known bool) history.StoredRollup {
	return history.StoredRollup{DailyRollupWrite: history.DailyRollupWrite{LogicalSource: provider,
		Day: rollupTestDay, SourceTZ: zone, App: model.ClaudeCode, ProviderID: provider, Model: raw, RequestCount: count,
		Tokens: model.TokenCounts{Input: input, Output: output}}, ImportAt: at, BoundaryKnown: known}
}

func rollupTestHistory(t *testing.T, writes []history.EventWrite) *history.DB {
	t.Helper()
	ctx := context.Background()
	h, err := history.Open(ctx, filepath.Join(testutil.RecycledTempDir(t), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	})
	if summary, err := h.WriteCollected(ctx, writes, nil); err != nil || summary.Inserted != uint64(len(writes)) {
		t.Fatalf("seed detail: %+v %v", summary, err)
	}
	return h
}

func rollupTestRead(t *testing.T, h *history.DB) *history.ReadSnapshot {
	t.Helper()
	read, err := h.ReadSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := read.Close(); err != nil {
			t.Error(err)
		}
	})
	return read
}

func TestRollupSelectionABCAndFrozenEarliestLegacy(t *testing.T) {
	ctx := context.Background()
	first := rollupTestInstant(t, "2026-05-11T10:00:00Z")
	later := first.Add(2 * time.Hour)
	between := first.Add(time.Hour)
	writes := []history.EventWrite{
		rollupTestEvent("a", "model-a", "model-a", first, 7, 3),
		rollupTestEvent("b1", "model-b", "model-b", first, 10, 3),
		rollupTestEvent("b2", "model-b", "model-b", between, 200, 40),
		rollupTestEvent("c", "model-c", "model-c", first, 40, 20),
		rollupTestEvent("d", "model-d", "model-d", first, 25, 0),
		rollupTestEvent("legacy", "model-legacy", "model-legacy", later, 4, 5),
	}
	h := rollupTestHistory(t, writes)
	read := rollupTestRead(t, h)
	// A post-freeze write must not upgrade a B bucket to A.
	if _, err := h.WriteCollected(ctx, []history.EventWrite{rollupTestEvent("new", "model-b", "model-b", first, 100, 100)}, nil); err != nil {
		t.Fatal(err)
	}
	rows := []history.StoredRollup{
		rollupTestRow("a", "model-a", "UTC", 1, 7, 3, &first, false),
		rollupTestRow("b1", "model-b", "UTC", 1, 34, 10, &first, true),
		rollupTestRow("b2", "model-b", "UTC", 1, 66, 20, &later, true),
		rollupTestRow("c", "model-c", "UTC", 1, 30, 40, &first, true),
		rollupTestRow("d", "model-d", "UTC", 2, 20, 0, &first, true),
		rollupTestRow("legacy-known", "model-legacy", "UTC", 1, 8, 4, &first, true),
		rollupTestRow("legacy-old", "model-legacy", "UTC", 1, 9, 5, &first, false),
		rollupTestRow("pure", "model-pure", "UTC", 1, 11, 12, nil, false),
	}
	p := pricing.New()
	got, err := selectRollups(ctx, read, rows, aggregate.ByDay, rollupTestRange(t, timeutil.QueryRangeOptions{}, time.UTC), "UTC", nil, RollupsAuto, p)
	if err != nil {
		t.Fatal(err)
	}
	c := got.Coverage
	wantConflicts := []string{"crossed_token_buckets", "opposed_requests_tokens"}
	if c.DetailBuckets != 3 || c.DetailSelectedBuckets != 1 || c.CoveredBuckets != 2 ||
		c.UnresolvedBuckets != 2 || c.RollupBuckets != 1 || !reflect.DeepEqual(c.ConflictKinds, wantConflicts) ||
		c.CoveredDetailTokens.Input.String() != "14" || c.CoveredDetailTokens.Output.String() != "8" ||
		c.UnresolvedCoveredTokens.Input.String() != "50" || c.UnresolvedCoveredTokens.Output.String() != "40" {
		t.Fatalf("coverage = %+v", c)
	}
	if c.LegacyBoundary == nil || !strings.Contains(*c.LegacyBoundary, "有 1 个") ||
		c.MultiBatchBoundary == nil || !strings.Contains(*c.MultiBatchBoundary, "有 1 个") || c.TimezoneMismatch != nil {
		t.Fatalf("boundary diagnostics = %+v", c)
	}
	if len(got.CoveredDetail) != 2 || got.CoveredDetail[0].ModelIdentity != "modelb" ||
		got.CoveredDetail[0].Since == nil || !got.CoveredDetail[0].Since.Equal(first) ||
		got.CoveredDetail[1].ModelIdentity != "modellegacy" || got.CoveredDetail[1].Since != nil {
		t.Fatalf("covered detail = %+v", got.CoveredDetail)
	}
	var sources []string
	for _, r := range got.Contributions {
		sources = append(sources, r.Source)
	}
	if want := []string{"b1", "b2", "legacy-known", "legacy-old", "pure"}; !reflect.DeepEqual(sources, want) {
		t.Fatalf("ordered contributions = %v, want %v", sources, want)
	}
	b := aggregate.NewState(aggregate.ByDay, time.UTC, p)
	b.SetCoveredDetail(got.CoveredDetail)
	for _, w := range writes[1:3] {
		if err := b.Push(aggregate.Event{TS: w.TS, Agent: w.App, Model: w.ModelRaw, Tokens: w.Tokens}); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range got.Contributions[:2] {
		if err := b.PushRollup(r); err != nil {
			t.Fatal(err)
		}
	}
	finished, err := b.Finish()
	if err != nil || finished.Totals.Requests != 3 || finished.Totals.Tokens.Input.String() != "300" ||
		finished.Totals.Tokens.Output.String() != "70" {
		t.Fatalf("post-earliest detail must survive, got totals %+v: %v", finished.Totals, err)
	}
}

func TestRollupSelectionKeepsSameDayModelSeparateAcrossSourceZones(t *testing.T) {
	ctx := context.Background()
	detailAt := rollupTestInstant(t, "2026-05-11T18:00:00Z")
	snapshot := rollupTestInstant(t, "2026-05-12T04:00:00Z")
	const modelRaw = "zone-test-model"
	w := rollupTestEvent("utc-only-day", modelRaw, modelRaw, detailAt, 40, 20)
	h := rollupTestHistory(t, []history.EventWrite{w})
	rolls := []history.DailyRollupWrite{
		rollupTestRow("a", modelRaw, "UTC", 1, 30, 0, &snapshot, true).DailyRollupWrite,
		rollupTestRow("b", modelRaw, "Asia/Shanghai", 1, 0, 40, &snapshot, true).DailyRollupWrite,
	}
	for i := range rolls {
		rolls[i].LogicalSource = "synthetic-ccs"
		rolls[i].Revision = 1
	}
	written, err := h.ApplyRollupImport(ctx, rolls, history.KeepExisting, history.ImportRunRecord{
		LogicalSource: "synthetic-ccs", SourcePath: "fixture", SourceSchema: "daily",
		StartedUTC: timeutil.FormatTimestampUTC(snapshot), Status: "committed", ImportRevision: history.ImportRunRevisionDecimalCost,
	}, nil)
	if err != nil || written.Rollups.Inserted != 2 {
		t.Fatalf("persist two providers in different source zones: %+v: %v", written, err)
	}
	read := rollupTestRead(t, h)
	rows, err := read.DailyRollups(ctx, history.QueryApps{})
	if err != nil || len(rows) != 2 || rows[0].SourceTZ != "UTC" || rows[1].SourceTZ != "Asia/Shanghai" {
		t.Fatalf("frozen rollups = %+v: %v", rows, err)
	}
	p := pricing.New()
	got, err := selectRollups(ctx, read, rows, aggregate.ByModel, rollupTestRange(t, timeutil.QueryRangeOptions{}, time.UTC), "UTC", nil, RollupsAuto, p)
	if err != nil {
		t.Fatal(err)
	}
	c := got.Coverage
	if c.DetailSelectedBuckets != 1 || c.RollupBuckets != 1 || c.UnresolvedBuckets != 0 ||
		len(c.ConflictKinds) != 0 || c.TimezoneMismatch != nil || len(got.CoveredDetail) != 0 ||
		len(got.Contributions) != 1 || got.Contributions[0].SourceTZ != "Asia/Shanghai" {
		t.Fatalf("mixed-zone selection = %+v / %+v", c, got.Contributions)
	}
	a := aggregate.NewState(aggregate.ByModel, time.UTC, p)
	a.SetCoveredDetail(got.CoveredDetail)
	if err := read.ScanCoverageEvents(ctx, &w.App, modelRaw, detailAt.Unix(), detailAt.Unix()+1, a.PushEvent); err != nil {
		t.Fatal(err)
	}
	if err := a.PushRollup(got.Contributions[0]); err != nil {
		t.Fatal(err)
	}
	res, err := a.Finish()
	if err != nil || res.Totals.Requests != 2 || res.Totals.Tokens.Input.String() != "40" ||
		res.Totals.Tokens.Output.String() != "60" {
		t.Fatalf("mixed-zone totals = %+v: %v", res.Totals, err)
	}
}

func TestRollupSelectionTimeBoundsAndScope(t *testing.T) {
	ctx := context.Background()
	read := rollupTestRead(t, rollupTestHistory(t, nil))
	rows := []history.StoredRollup{
		rollupTestRow("utca", "model-a", "UTC", 1, 9, 3, nil, false),
		rollupTestRow("sh", "model-a", "Asia/Shanghai", 1, 4, 6, nil, false),
		rollupTestRow("invalid", "model-a", "Local", 1, 7, 5, nil, false),
		rollupTestRow("previous", "model-b", "America/Los_Angeles", 1, 7, 8, nil, false),
	}
	rows[3].Day = "2026-05-10"
	p := pricing.New()
	day := rollupTestDay
	r := rollupTestRange(t, timeutil.QueryRangeOptions{From: &day, To: &day}, time.UTC)
	got, err := selectRollups(ctx, read, rows, aggregate.ByModel, r, "UTC", nil, RollupsAuto, p)
	if err != nil || len(got.Contributions) != 1 || got.Contributions[0].Source != "utca" ||
		got.Coverage.TimezoneMismatch == nil ||
		!strings.Contains(*got.Coverage.TimezoneMismatch, "（Asia/Shanghai、Local）") {
		t.Fatalf("day scope and diagnostics = %+v: %v", got, err)
	}
	other := model.Codex
	got, err = selectRollups(ctx, nil, rows, aggregate.ByDay, r, "UTC", &other, RollupsAuto, p)
	if err != nil || len(got.Contributions) != 0 || got.Coverage.TimezoneMismatch != nil {
		t.Fatalf("out-of-agent rows must not participate or scan = %+v: %v", got, err)
	}
	got, err = selectRollups(ctx, nil, rows, aggregate.ByDay, r, "UTC", nil, DetailOnly, p)
	if err != nil || len(got.Contributions) != 0 || got.Coverage.TimezoneMismatch != nil {
		t.Fatalf("explicit detail-only must not report exclusions or scan = %+v: %v", got, err)
	}
	start, end := "2026-05-11T22:15", "2026-05-11T22:30"
	r = rollupTestRange(t, timeutil.QueryRangeOptions{StartAt: &start, EndAt: &end}, time.UTC)
	got, err = selectRollups(ctx, nil, rows[1:2], aggregate.ByModel, r, "UTC", nil, RollupsAuto, p)
	if err != nil || len(got.Contributions) != 0 || !got.Coverage.RollupsExcludedForInstantRange || got.Coverage.TimezoneMismatch != nil {
		t.Fatalf("instant scope uses display-zone civil dates and no scan = %+v: %v", got, err)
	}
	got, err = selectRollups(ctx, nil, rows[3:], aggregate.ByModel, r, "UTC", nil, RollupsAuto, p)
	if err != nil || got.Coverage.RollupsExcludedForInstantRange {
		t.Fatalf("instant scope without intersecting date must not warn = %+v: %v", got, err)
	}
}

func TestRollupSelectionPagesIdentitiesAndMergesOverlappingWindows(t *testing.T) {
	// Same timestamp page ties, plus enough distinct models to put the
	// requested one on the second page of the covering index.
	at := rollupTestInstant(t, "2026-05-10T16:00:00Z")
	var writes []history.EventWrite
	for i := range 257 {
		key := fmt.Sprintf("other%03d", i)
		writes = append(writes, rollupTestEvent(key, key, key, at, 1, 1),
			rollupTestEvent("wanted"+key, "z-model", "zmodel", at, 1, 1))
	}
	for _, offset := range []int{1, 8} {
		writes = append(writes, rollupTestEvent(fmt.Sprint(offset), "z-model", "zmodel", at.AddDate(0, 0, offset), 1, 1))
	}
	read := rollupTestRead(t, rollupTestHistory(t, writes))
	var rows []history.StoredRollup
	for _, day := range []string{"2026-05-11", "2026-05-12", "2026-05-19"} {
		row := rollupTestRow(day, "z-model", "Asia/Shanghai", 300, 300, 300, nil, false)
		row.Day = day
		rows = append(rows, row)
	}
	got, err := selectRollups(t.Context(), read, rows, aggregate.ByModel, rollupTestRange(t, timeutil.QueryRangeOptions{}, time.UTC), "UTC", nil, RollupsAuto, pricing.New())
	if err != nil || len(got.CoveredDetail) != 3 || got.Coverage.CoveredDetailTokens.Input.String() != "259" {
		t.Fatalf("lost or duplicated covered detail: %+v, %v", got.Coverage, err)
	}
}
