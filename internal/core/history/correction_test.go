package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const (
	rollupTestExact   = "12144.004567890123456789"
	rollupTestRounded = "12144.004567890124"
	rollupTestStart   = "2026-06-01T01:00:00Z"
)

func TestCCSRollupRepairsLegacyPrecisionWithoutMovingOriginalBoundary(t *testing.T) {
	ctx := context.Background()
	db := openRollupTestHistory(t, ctx)
	row := rollupTestWrite(t, rollupTestExact)
	runID, rowID := seedRollupTestRow(t, ctx, db, row, rollupTestRounded, 2)
	t1, err := time.Parse(time.RFC3339Nano, rollupTestStart)
	if err != nil {
		t.Fatal(err)
	}
	intervening := t1.Add(time.Hour)
	rollupExec(t, ctx, db, `INSERT INTO usage_events(event_key, app, ts_seconds, ts_nanos,
		model_raw, model_identity, identity_revision, input_tokens, output_tokens, cache_write_tokens,
		cache_read_tokens, observed_at_utc, observed_at_seconds, observed_at_nanos, parser_revision)
		VALUES('intervening', 'claude-code', ?, 0, 'model', 'model', 1, '200', '20', '40',
			'60', ?, ?, 0, 3)`, intervening.Unix(), intervening.Format(time.RFC3339Nano), intervening.Unix())

	before := rollupTestGeneration(t, ctx, db)
	incoming := newRollupTestRun()
	if class, err := db.ClassifyRollup(ctx, row); err != nil || class != RollupUnchanged {
		t.Fatalf("preview = %v, %v; want Unchanged", class, err)
	}
	after, err := db.ApplyRollupImport(ctx, []DailyRollupWrite{row}, KeepExisting, incoming, &before)
	if err != nil || after.RunID == runID || after.Rollups.Unchanged != 1 ||
		after.Rollups.Inserted != 0 || after.Rollups.Replaced != 0 || after.GenerationAfter != before+1 {
		t.Fatalf("legacy repair outcome = %+v, %v", after, err)
	}
	verifyOriginal := func() {
		t.Helper()
		var id, owner, revision int64
		var saved, started string
		err := db.db.QueryRowContext(ctx, `SELECT c.id,c.source_cost_usd,c.import_run_id,c.revision,i.started_utc
			FROM ccs_daily_usage c JOIN import_runs i ON i.id=c.import_run_id`).Scan(&id, &saved, &owner, &revision, &started)
		if err != nil || id != rowID || saved != rollupTestExact || owner != runID || revision != 7 || started != rollupTestStart {
			t.Fatalf("stored original = (%d, %q, %d, %d, %q), %v", id, saved, owner, revision, started, err)
		}
		rollups, err := db.DailyRollups(ctx, nil)
		if err != nil || len(rollups) != 1 || !rollups[0].BoundaryKnown ||
			rollups[0].ImportAt == nil || !rollups[0].ImportAt.Equal(t1) {
			t.Fatalf("stored coverage boundary = %+v, %v", rollups, err)
		}
		var events int
		if err := db.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_events
			WHERE ts_seconds > ? AND origin_rank=1 AND event_key='intervening'`, rollups[0].ImportAt.Unix()).Scan(&events); err != nil || events != 1 {
			t.Fatalf("intervening native fact available past coverage boundary = %d, %v", events, err)
		}
	}
	verifyOriginal()
	again, err := db.ApplyRollupImport(ctx, []DailyRollupWrite{row}, KeepExisting, incoming, &after.GenerationAfter)
	if err != nil || again.Rollups.Unchanged != 1 || again.GenerationAfter != after.GenerationAfter {
		t.Fatalf("idempotent reimport = %+v, %v", again, err)
	}
	verifyOriginal()
	var audits int
	if err := db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM import_runs").Scan(&audits); err != nil || audits != 3 {
		t.Fatalf("original and both reimports should exist in audit: %d, %v", audits, err)
	}
}

func TestCCSRollupExactConfirmationInvalidatesStalePreviewAndUsesExactScope(t *testing.T) {
	ctx := context.Background()
	db := openRollupTestHistory(t, ctx)
	base := rollupTestWrite(t, "1")
	base.ProviderID = "a<&>\u2028\u2029"
	runID, rowID := seedRollupTestRow(t, ctx, db, base, "1", 2)
	changed := base
	changed.SourceCostUSD = rollupTestMoney(t, "1.00000000000000000001")
	before := rollupTestGeneration(t, ctx, db)
	if class, err := db.ClassifyRollup(ctx, changed); err != nil || class != RollupUnchanged {
		t.Fatalf("unconfirmed value did not qualify for repair: %v, %v", class, err)
	}
	after, err := db.ApplyRollupImport(ctx, []DailyRollupWrite{base}, KeepExisting, newRollupTestRun(), &before)
	if err != nil || after.GenerationAfter != before+1 || after.Rollups.Unchanged != 1 {
		t.Fatalf("confirming exact legacy amount = %+v, %v", after, err)
	}
	var marker string
	markerKey := fmt.Sprintf("ccs_rollup_cost_exact:%d:%d", rowID, runID)
	if err := db.db.QueryRowContext(ctx, "SELECT value FROM history_meta WHERE key=?", markerKey).Scan(&marker); err != nil {
		t.Fatal(err)
	}
	expectedMarker := `["ccs","2026-06-01","claude-code","a<&>` + "\u2028\u2029" + `","model","","",7]`
	if marker != expectedMarker {
		t.Errorf("scope = %q, want Rust-compatible %q", marker, expectedMarker)
	}

	if class, err := db.ClassifyRollup(ctx, changed); err != nil || class != RollupConflicting {
		t.Fatalf("revision was confirmed: classify later low-bit change = %v, %v", class, err)
	}
	if _, err := db.ApplyRollupImport(ctx, []DailyRollupWrite{changed}, TakeSource, newRollupTestRun(), &before); err == nil || !strings.Contains(err.Error(), "重新预览") {
		t.Errorf("stale explicit replacement was not rejected in the write transaction: %v", err)
	}
	kept, err := db.ApplyRollupImport(ctx, []DailyRollupWrite{changed}, KeepExisting, newRollupTestRun(), &after.GenerationAfter)
	if err != nil || kept.Rollups.Conflicted != 1 || kept.GenerationAfter != after.GenerationAfter {
		t.Fatalf("keep conflicting rollup = %+v, %v", kept, err)
	}
	taken, err := db.ApplyRollupImport(ctx, []DailyRollupWrite{changed}, TakeSource, newRollupTestRun(), &kept.GenerationAfter)
	if err != nil || taken.Rollups.Replaced != 1 || taken.GenerationAfter != kept.GenerationAfter+1 {
		t.Fatalf("explicit replacement = %+v, %v", taken, err)
	}
	var updatedID, updatedRun, updatedRevision int64
	var updatedAmount string
	err = db.db.QueryRowContext(ctx, "SELECT id,import_run_id,revision,source_cost_usd FROM ccs_daily_usage").Scan(
		&updatedID, &updatedRun, &updatedRevision, &updatedAmount)
	if err != nil || updatedID != rowID || updatedRun != taken.RunID || updatedRevision != changed.Revision || updatedAmount != changed.SourceCostUSD.String() {
		t.Errorf("replacement row = (%d,%d,%d,%q), %v", updatedID, updatedRun, updatedRevision, updatedAmount, err)
	}
	if err := db.db.QueryRowContext(ctx, "SELECT value FROM history_meta WHERE key=?", markerKey).Scan(&marker); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("replacement retained legacy marker: %v", err)
	}
}

func TestCCSRollupPrecisionMarkerDoesNotFollowReusedRowID(t *testing.T) {
	ctx := context.Background()
	db := openRollupTestHistory(t, ctx)
	row := rollupTestWrite(t, "1")
	run, id := seedRollupTestRow(t, ctx, db, row, "1", 2)
	if _, err := db.ApplyRollupImport(ctx, []DailyRollupWrite{row}, KeepExisting, newRollupTestRun(), nil); err != nil {
		t.Fatal(err)
	}
	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		"CREATE TEMP TABLE reusable_snapshot AS SELECT * FROM ccs_daily_usage",
		"DELETE FROM ccs_daily_usage",
		"UPDATE reusable_snapshot SET provider_id='another-provider'",
		"INSERT INTO ccs_daily_usage SELECT * FROM reusable_snapshot",
		"DROP TABLE reusable_snapshot",
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	row.ProviderID = "another-provider"
	row.SourceCostUSD = rollupTestMoney(t, "1.00000000000000000001")
	if class, err := db.ClassifyRollup(ctx, row); err != nil || class != RollupUnchanged {
		t.Fatalf("marker followed reused ID: %v, %v", class, err)
	}
	if out, err := db.ApplyRollupImport(ctx, []DailyRollupWrite{row}, KeepExisting, newRollupTestRun(), nil); err != nil || out.Rollups.Unchanged != 1 {
		t.Fatalf("repair reused row = %+v, %v", out, err)
	}
	var storedID, storedRun int64
	var amount string
	err = db.db.QueryRowContext(ctx, "SELECT id,import_run_id,source_cost_usd FROM ccs_daily_usage").
		Scan(&storedID, &storedRun, &amount)
	if err != nil || storedID != id || storedRun != run || amount != row.SourceCostUSD.String() {
		t.Errorf("repaired reused row = (%d,%d,%q), %v", storedID, storedRun, amount, err)
	}
}

func TestCCSRollupMustKnowHistoricalImportRevisionBeforeRepairing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		revision int64
		detach   bool
	}{
		{"unknown-revision", 0, false},
		{"already-exact-import", 3, false},
		{"detached-legacy", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := openRollupTestHistory(t, ctx)
			row := rollupTestWrite(t, rollupTestExact)
			seedRollupTestRow(t, ctx, db, row, rollupTestRounded, tc.revision)
			if tc.detach {
				rollupExec(t, ctx, db, "UPDATE ccs_daily_usage SET import_run_id=NULL")
			}
			before := rollupTestGeneration(t, ctx, db)
			if class, err := db.ClassifyRollup(ctx, row); err != nil || class != RollupConflicting {
				t.Fatalf("unproven old floating point classification = %v, %v", class, err)
			}
			out, err := db.ApplyRollupImport(ctx, []DailyRollupWrite{row}, KeepExisting, newRollupTestRun(), nil)
			if err != nil || out.Rollups.Conflicted != 1 || out.GenerationAfter != before {
				t.Fatalf("unproven old floating point write result = %+v, %v", out, err)
			}
		})
	}
}

func openRollupTestHistory(t *testing.T, ctx context.Context) *DB {
	t.Helper()
	db, err := Open(ctx, filepath.Join(testutil.RecycledTempDir(t), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func rollupTestWrite(t *testing.T, cost string) DailyRollupWrite {
	t.Helper()
	return DailyRollupWrite{
		LogicalSource: "ccs", Day: "2026-06-01", SourceTZ: "UTC", App: model.ClaudeCode,
		ProviderID: "provider", Model: "model", RequestCount: 10,
		Tokens:         model.TokenCounts{Input: 1000, Output: 100, CacheWrite: 200, CacheRead: 300},
		InputSemantics: 2, SourceCostUSD: rollupTestMoney(t, cost),
	}
}

func rollupTestMoney(t *testing.T, cost string) *decimal.Decimal {
	t.Helper()
	d, err := decimal.ParseInput(cost)
	if err != nil {
		t.Fatal(err)
	}
	return &d
}

func newRollupTestRun() ImportRunRecord {
	return ImportRunRecord{
		LogicalSource: "ccs", SourcePath: "synthetic.db", SourceSchema: "test",
		StartedUTC: "2026-06-01T03:00:00Z", Status: "committed", ImportRevision: 3,
	}
}

func seedRollupTestRow(t *testing.T, ctx context.Context, db *DB, row DailyRollupWrite, cost string, importRevision int64) (runID, rowID int64) {
	t.Helper()
	runID = rollupExec(t, ctx, db, `INSERT INTO import_runs(logical_source,source_path,source_schema,started_utc,committed_utc,status,import_revision)
		VALUES('ccs','synthetic.db','test',?,?,'committed',?)`, rollupTestStart, rollupTestStart, importRevision)
	rowID = rollupExec(t, ctx, db, `INSERT INTO ccs_daily_usage(logical_source,day,source_tz,app,provider_id,model,request_model,
		pricing_model,request_count,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,input_semantics,source_cost_usd,import_run_id,revision)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,7)`, row.LogicalSource, row.Day, row.SourceTZ, row.App.String(),
		row.ProviderID, row.Model, row.RequestModel, row.PricingModel, row.RequestCount,
		strconv.FormatUint(row.Tokens.Input, 10), strconv.FormatUint(row.Tokens.Output, 10),
		strconv.FormatUint(row.Tokens.CacheWrite, 10), strconv.FormatUint(row.Tokens.CacheRead, 10),
		row.InputSemantics, cost, runID)
	return runID, rowID
}

func rollupExec(t *testing.T, ctx context.Context, db *DB, stmt string, args ...any) int64 {
	t.Helper()
	res, err := db.db.ExecContext(ctx, stmt, args...)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func rollupTestGeneration(t *testing.T, ctx context.Context, db *DB) uint64 {
	t.Helper()
	var raw string
	if err := db.db.QueryRowContext(ctx, "SELECT value FROM history_meta WHERE key='generation'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
