package history

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestLegacyProxyRejectsConflictingDonorWithoutPreview(t *testing.T) {
	ctx := t.Context()
	db := openRollupTestHistory(t, ctx)
	const key = "ccs|claude|proxy|p1"
	w := ccsBatchTestEvent(key, key, time.Unix(1700000000, 0).UTC(), 100, "s|msg|2")
	session := "x"
	w.SessionID = &session
	apply := func() error {
		_, err := db.ApplyImportBatch(ctx, []EventWrite{w}, nil, KeepExisting, newRollupTestRun(), nil)
		return err
	}
	if _, err := db.WriteCollected(ctx, []EventWrite{w}, nil); err != nil {
		t.Fatal(err)
	}
	before := rollupTestGeneration(t, ctx, db)
	w.Aliases[0].Value = model.IdentityPair("s|msg", "2")
	if err := apply(); err == nil || !strings.Contains(err.Error(), "身份冲突") {
		t.Fatalf("mismatched proxy: %v", err)
	}
	if rollupTestGeneration(t, ctx, db) != before || ccsAuditShape(t, ctx, db) != [4]int{1, 1, 0, 0} {
		t.Fatal("rejected reimport changed history")
	}
}

func TestLegacyProxyChecksEveryDonor(t *testing.T) {
	ctx := t.Context()
	db := openRollupTestHistory(t, ctx)
	const key = "ccs|claude|proxy|p2"
	session := "x"
	write := func(ids ...string) EventWrite {
		w := ccsBatchTestEvent(key, key, time.Unix(1700000000, 0).UTC(), 100, ids...)
		w.SessionID = &session
		return w
	}
	commit := func(w EventWrite) error {
		_, err := db.ApplyImportBatch(ctx, []EventWrite{w}, nil, KeepExisting, newRollupTestRun(), nil)
		return err
	}
	if err := commit(write("x|old3")); err != nil {
		t.Fatal(err)
	}
	valid := model.IdentityPair("x", "old|3")
	if err := commit(write(valid, "x|aux")); err != nil {
		t.Fatal(err)
	}
	before := rollupTestGeneration(t, ctx, db)
	encoded := model.IdentityPair("s|msg", "2")
	for _, w := range []EventWrite{write("s|2"), write(encoded), write("x|aux", encoded), write("s|2", valid), write(valid, "s|2")} {
		_, err := db.ClassifyImport(ctx, []EventWrite{w}, nil)
		if err == nil || !strings.Contains(err.Error(), "身份冲突") {
			t.Errorf("preview %v: %v", w.Aliases, err)
		}
		if err := commit(w); err == nil || !strings.Contains(err.Error(), "身份冲突") {
			t.Errorf("commit %v: %v", w.Aliases, err)
		}
	}
	if rollupTestGeneration(t, ctx, db) != before || ccsAuditShape(t, ctx, db) != [4]int{1, 1, 0, 2} {
		t.Fatal("rejected batch changed history")
	}
}

func TestCCSBatchPreviewSimulatesAliasesWithoutClaimingAlternateEventKeys(t *testing.T) {
	ctx := context.Background()
	db := openRollupTestHistory(t, ctx)
	stamp := time.Date(2026, 4, 3, 12, 0, 0, 0, time.UTC)
	w1 := ccsBatchTestEvent("event-one", "origin-one", stamp, 3, "original")
	w2 := ccsBatchTestEvent("alternate", "origin-two", stamp, 3, "original", "forwarded")
	w3 := ccsBatchTestEvent("event-three", "origin-three", stamp, 3, "forwarded")
	w4 := ccsBatchTestEvent("alternate", "origin-four", stamp.Add(time.Hour), 5)
	writes := []EventWrite{w1, w2, w3, w4}
	rollups := []DailyRollupWrite{rollupTestWrite(t, rollupTestExact)}
	before := rollupTestGeneration(t, ctx, db)
	preview, err := db.ClassifyImport(ctx, writes, rollups)
	want := []WriteClass{Insert, Unchanged, Unchanged, Insert}
	if err != nil || preview.Generation != before || !reflect.DeepEqual(preview.Events, want) || !reflect.DeepEqual(preview.Rollups, []RollupClass{RollupNew}) {
		t.Fatalf("preview=%+v, err=%v, want=%v", preview, err, want)
	}
	if got := ccsAuditShape(t, ctx, db); got != [4]int{} {
		t.Fatalf("preview changed history: %v", got)
	}
	committed, err := db.ApplyImportBatch(ctx, writes, rollups, KeepExisting, newRollupTestRun(), &preview.Generation)
	if err != nil || committed.GenerationAfter != before+1 || committed.Events.Inserted != 2 || committed.Events.Unchanged != 2 || committed.Rollups.Inserted != 1 || committed.Events.InsertedTokens.Input.String() != "8" {
		t.Fatalf("commit = %+v, err=%v", committed, err)
	}
	if got := ccsAuditShape(t, ctx, db); got != [4]int{2, 4, 1, 1} {
		t.Fatalf("commit not persisted as one union: %v", got)
	}
	var audited string
	if err := db.db.QueryRowContext(ctx, `SELECT net_input_tokens FROM import_runs WHERE id=?`, committed.RunID).Scan(&audited); err != nil || audited != "8" {
		t.Fatalf("audit net=%q, err=%v", audited, err)
	}
	var attached int
	if err := db.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_origins WHERE import_run_id=?`, committed.RunID).Scan(&attached); err != nil || attached != 4 {
		t.Fatalf("audit origin links=%d, err=%v", attached, err)
	}
	if writes[0].Origins[0].ImportRunID != nil {
		t.Fatal("commit mutated preview write objects")
	}
	if _, err := db.ApplyImportBatch(ctx, nil, nil, KeepExisting, newRollupTestRun(), &before); err == nil || !strings.Contains(err.Error(), "generation") {
		t.Fatalf("stale generation accepted: %v", err)
	}
	if got := ccsAuditShape(t, ctx, db); got != [4]int{2, 4, 1, 1} {
		t.Fatalf("stale commit left audit: %v", got)
	}
}

func TestCCSBatchRollupFailureRollsBackRequestsAndAudit(t *testing.T) {
	ctx := context.Background()
	db := openRollupTestHistory(t, ctx)
	stamp := time.Date(2026, 4, 3, 12, 0, 0, 0, time.UTC)
	w := ccsBatchTestEvent("new-event", "its-origin", stamp, 42, "message")
	bad := rollupTestWrite(t, rollupTestExact)
	bad.RequestCount = math.MaxUint64
	before := rollupTestGeneration(t, ctx, db)
	if _, err := db.ApplyImportBatch(ctx, []EventWrite{w}, []DailyRollupWrite{bad}, KeepExisting, newRollupTestRun(), &before); err == nil {
		t.Fatal("invalid rollup unexpectedly committed")
	}
	if got := ccsAuditShape(t, ctx, db); got != [4]int{} {
		t.Fatalf("invalid rollup left requests, rollups or audit behind: %v", got)
	}
	if got := rollupTestGeneration(t, ctx, db); got != before {
		t.Fatalf("invalid rollup advanced history generation: %d, before=%d", got, before)
	}
}

func ccsBatchTestEvent(key, origin string, stamp time.Time, input uint64, ids ...string) EventWrite {
	w := EventWrite{EventKey: key, App: model.ClaudeCode, TS: stamp, ObservedAt: stamp, ModelRaw: "synthetic", ModelIdentity: "synthetic",
		Precedence: CcsImport, Tokens: model.TokenCounts{Input: input}, Origins: []EventOrigin{{Kind: "ccs_request", Key: origin, App: model.ClaudeCode, ParserRevision: ParserRevision, TSPrecisionSeconds: true}}}
	for _, id := range ids {
		w.Aliases = append(w.Aliases, EventAlias{App: w.App, Scheme: "claude-message", Value: id})
	}
	return w
}

func ccsAuditShape(t *testing.T, ctx context.Context, db *DB) [4]int {
	t.Helper()
	var shape [4]int
	if err := db.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM usage_events),
		(SELECT COUNT(*) FROM event_origins), (SELECT COUNT(*) FROM ccs_daily_usage), (SELECT COUNT(*) FROM import_runs)`).Scan(&shape[0], &shape[1], &shape[2], &shape[3]); err != nil {
		t.Fatal(err)
	}
	return shape
}
