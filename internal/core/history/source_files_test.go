package history

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestSourceFileCRUDPreservesSuccessAndHistoricalFacts(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	key := SourceFileKey{App: model.ClaudeCode, Root: "/synthetic/root", Path: "/synthetic/root/session.jsonl"}
	const stamp = "2026-09-01T01:00:00Z"
	success := stamp
	original := SourceFileRecord{
		Key: key, Fingerprint: "initial", SizeBytes: 120, MTimeMS: 21, ContextRevision: "context-a",
		LastSuccessUTC: &success,
		Stats: SourceCollectStats{
			LinesSeen: 19, BadLines: 2, SkippedSidechain: 3, SkippedSynthetic: 4,
			SkippedZeroUsage: 5, SkippedNoModel: 6, IgnoredTokenUsageRecord: 7, Events: 8,
		},
	}
	if _, err := db.SourceFile(ctx, key); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("query absent registration = %v", err)
	}
	if err := db.TouchSourceFile(ctx, original); err != nil {
		t.Fatal(err)
	}
	record, err := db.SourceFile(ctx, key)
	if err != nil || record.State != "present" || record.Observations != 1 || record.LastSeenUTC == nil ||
		record.LastSuccessUTC == nil || *record.LastSuccessUTC != stamp || record.Stats != original.Stats {
		t.Fatalf("initial source row = %+v, %v", record, err)
	}
	n, err := db.MarkSourcesMissing(ctx, []SourceFileKey{key, {App: key.App, Root: key.Root, Path: "unknown"}})
	if err != nil || n != 1 {
		t.Fatalf("marked missing %d, %v", n, err)
	}
	record, err = db.SourceFile(ctx, key)
	if err != nil || record.State != "missing" || record.Fingerprint != "initial" || record.Observations != 1 {
		t.Fatalf("missing overwrote a fingerprint: %+v, %v", record, err)
	}
	ok, err := db.MarkSourceUnreadable(ctx, key, "synthetic permission error")
	if err != nil || !ok {
		t.Fatalf("mark unreadable = %v, %v", ok, err)
	}
	record, err = db.SourceFile(ctx, key)
	if err != nil || record.State != "unreadable" || record.Fingerprint != "initial" ||
		record.Diagnostic == nil || *record.Diagnostic != "synthetic permission error" {
		t.Fatalf("unreadable source = %+v, %v", record, err)
	}

	next := original
	next.Fingerprint, next.SizeBytes, next.ContextRevision, next.LastSuccessUTC = "fresh", 200, "context-b", nil
	next.Stats = SourceCollectStats{Events: 3}
	if err := db.TouchSourceFile(ctx, next); err != nil {
		t.Fatal(err)
	}
	record, err = db.SourceFile(ctx, key)
	if err != nil || record.State != "present" || record.Observations != 2 ||
		record.Fingerprint != "fresh" || record.SizeBytes != 200 || record.ContextRevision != "context-b" ||
		record.Stats != next.Stats || record.LastSuccessUTC == nil || *record.LastSuccessUTC != stamp {
		t.Fatalf("reappeared source = %+v, %v", record, err)
	}

	// Fingerprint reset is not history deletion, nor a query-generation change.
	if _, err := db.db.ExecContext(ctx, `INSERT INTO usage_events(
id,event_key,app,ts_seconds,ts_nanos,model_raw,model_identity,identity_revision,
input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,observed_at_utc,observed_at_seconds,observed_at_nanos,parser_revision)
VALUES(1,'synthetic','claude-code',2,0,'known','known',1,'1','0','0','0','1970-01-01T00:00:02Z',2,0,3)`); err != nil {
		t.Fatal(err)
	}
	if n, err := db.SourceFileCount(ctx); err != nil || n != 1 {
		t.Fatalf("source count = %d, %v", n, err)
	}
	if n, err := db.ResetFingerprints(ctx); err != nil || n != 1 {
		t.Fatalf("reset = %d, %v", n, err)
	}
	var eventCount int
	if err := db.reader.QueryRowContext(ctx, "SELECT count(*) FROM usage_events").Scan(&eventCount); err != nil || eventCount != 1 {
		t.Fatalf("reset event count = %d, %v", eventCount, err)
	}
	if generation, err := db.Generation(ctx); err != nil || generation != 0 {
		t.Fatalf("source registration changed query generation: %d, %v", generation, err)
	}
}

func TestTransactionSourceRegistrationInvalidatesOnlyOtherUnequalAntigravityRoots(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	makeRow := func(app model.AgentKind, root, path, fp, revision string) SourceFileRecord {
		return SourceFileRecord{Key: SourceFileKey{App: app, Root: root, Path: path}, Fingerprint: fp, ContextRevision: revision}
	}
	source, other := "/synthetic/transcript.jsonl", "/synthetic/other.jsonl"
	main := makeRow(model.AntigravityCLI, "/synthetic/a", source, "old", "1")
	badFingerprint := makeRow(model.AntigravityCLI, "/synthetic/b", source, "old", "2")
	badContext := makeRow(model.AntigravityCLI, "/synthetic/c", source, "new", "1")
	same := makeRow(model.AntigravityCLI, "/synthetic/d", source, "new", "2")
	unrelatedPath := makeRow(model.AntigravityCLI, "/synthetic/b", other, "old", "1")
	unrelatedApp := makeRow(model.ClaudeCode, "/synthetic/e", source, "old", "1")
	for _, r := range []SourceFileRecord{main, badFingerprint, badContext, same, unrelatedPath, unrelatedApp} {
		if err := db.TouchSourceFile(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	main.Fingerprint, main.ContextRevision = "new", "2"
	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := touchCollectedFilesInTx(ctx, sqlcgen.New(db.db).WithTx(tx), []SourceFileRecord{main}, nil, db.utcNow); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	data, err := db.SourceFiles(ctx)
	if err != nil || len(data) != 6 {
		t.Fatalf("source list = %+v, %v", data, err)
	}
	if data[0].Key != main.Key || data[1].Key != unrelatedPath.Key || data[2].Key != badFingerprint.Key ||
		data[3].Key != badContext.Key || data[4].Key != same.Key || data[5].Key != unrelatedApp.Key {
		t.Fatalf("source list is not ordered by app/root/path or lost identity: %+v", data)
	}
	byKey := map[SourceFileKey]string{
		main.Key: "new", badFingerprint.Key: "", badContext.Key: "", same.Key: "new",
		unrelatedPath.Key: "old", unrelatedApp.Key: "old",
	}
	for _, row := range data {
		if row.Fingerprint != byKey[row.Key] {
			t.Errorf("wrong root invalidation: %+v", row)
		}
		if row.Key != main.Key && row.Observations != 1 {
			t.Errorf("invalidating a root counted a false observation: %+v", row)
		}
	}
}

func TestSourceFileListAcrossKeysetPages(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	const count = MaxScanBatch + 17
	if _, err := db.db.ExecContext(ctx, `WITH RECURSIVE sample(n) AS (
  VALUES(1) UNION ALL SELECT n+1 FROM sample WHERE n<?1)
INSERT INTO source_files(app,root,path)
SELECT CASE WHEN n%2=0 THEN 'claude-code' ELSE 'codex' END,
  CASE WHEN n%3=0 THEN '' ELSE '/synthetic' END, printf('/fixture/%08d',n) FROM sample`, count); err != nil {
		t.Fatal(err)
	}
	rows, err := db.SourceFiles(ctx)
	if err != nil || len(rows) != count {
		t.Fatalf("source list across pages contains %d rows, %v", len(rows), err)
	}
	for i := 1; i < len(rows); i++ {
		before, now := rows[i-1].Key, rows[i].Key
		if before.App > now.App || before.App == now.App && (before.Root > now.Root ||
			before.Root == now.Root && before.Path >= now.Path) {
			t.Fatalf("source keyset order at %d: %v then %v", i, before, now)
		}
	}
}

func TestCollectedRegistrationsShareFactTransaction(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	key := SourceFileKey{App: model.ClaudeCode, Root: "/synthetic", Path: "/synthetic/session.jsonl"}
	rec := SourceFileRecord{Key: key, Fingerprint: "fixture"}
	observed := time.Unix(100, 10).UTC()
	write := EventWrite{EventKey: "synthetic-claude", App: key.App, TS: observed, ObservedAt: observed,
		ModelRaw: "known", ModelIdentity: "known", Precedence: NativeLog, Tokens: model.TokenCounts{Input: 1}}
	if _, err := db.db.ExecContext(ctx, `CREATE TRIGGER reject_fixture_registration BEFORE INSERT ON source_files
BEGIN SELECT RAISE(ABORT, 'synthetic registration failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{write}, nil, []SourceFileRecord{rec}); err == nil {
		t.Fatal("failed registration did not fail the round")
	}
	var events int
	if err := db.reader.QueryRowContext(ctx, "SELECT count(*) FROM usage_events").Scan(&events); err != nil || events != 0 {
		t.Fatalf("registration failure leaked events: %d, %v", events, err)
	}
	if generation, err := db.Generation(ctx); err != nil || generation != 0 {
		t.Fatalf("registration failure advanced generation: %d, %v", generation, err)
	}
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER reject_fixture_registration"); err != nil {
		t.Fatal(err)
	}
	if summary, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{write}, nil, []SourceFileRecord{rec}); err != nil || summary.Inserted != 1 {
		t.Fatalf("retry = %+v, %v", summary, err)
	}
	if _, err := db.SourceFile(ctx, key); err != nil {
		t.Fatal(err)
	}
	rec.Fingerprint = "new fixture"
	if _, err := db.WriteCollectedWithRegistrations(ctx, nil, nil, []SourceFileRecord{rec}); err != nil {
		t.Fatal(err)
	}
	if row, err := db.SourceFile(ctx, key); err != nil || row.Observations != 2 || row.Fingerprint != rec.Fingerprint {
		t.Fatalf("registration-only round = %+v, %v", row, err)
	}
	if generation, err := db.Generation(ctx); err != nil || generation != 1 {
		t.Fatalf("registration-only round advanced generation: %d, %v", generation, err)
	}
}
