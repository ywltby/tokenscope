package history

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestFutureSchemaRejectedWithoutOpeningWriter(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "history.db")
	uri := url.URL{Path: filepath.ToSlash(path)}
	raw, err := driver.Open("file:" + uri.EscapedPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE future (guard TEXT); INSERT INTO future VALUES ('keep'); PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if db, err := Open(context.Background(), path); err == nil {
		db.Close()
		t.Fatal("opened unsupported history schema")
	}
	after, err := os.ReadFile(path)
	entries, x := os.ReadDir(root)
	if err != nil || x != nil || sha256.Sum256(before) != sha256.Sum256(after) || len(entries) != 1 || entries[0].Name() != "history.db" {
		t.Fatalf("rejected future database changed: %v %v %v", err, x, entries)
	}
}

func TestMigrationLocksUseCanonicalDatabaseNotProcess(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ctx := context.Background()
	pathA, pathB := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
	a, err := Open(ctx, pathA)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	actual, key, err := normalizeHistoryPath(pathA)
	if err != nil || actual == "" {
		t.Fatal(err)
	}
	_, aliasKey, err := normalizeHistoryPath(filepath.Dir(pathA) + string(filepath.Separator) + "." + string(filepath.Separator) + filepath.Base(pathA))
	if err != nil || aliasKey != key {
		t.Fatalf("equivalent path did not share lock key: %v", err)
	}
	unlock := lockMigrationPath(key)
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	opened := make(chan error, 1)
	go func() {
		b, err := Open(ctx, pathB)
		if err == nil {
			err = b.Close()
		}
		opened <- err
	}()
	select {
	case err := <-opened:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Error("unrelated database shared the same migration mutex")
	}
	start := make(chan struct{})
	same := make(chan struct{})
	go func() {
		close(start)
		defer lockMigrationPath(aliasKey)()
		close(same)
	}()
	<-start
	select {
	case <-same:
		t.Error("same canonical key did not serialize")
	case <-time.After(80 * time.Millisecond):
	}
	unlock()
	locked = false
	select {
	case <-same:
	case <-time.After(3 * time.Second):
		t.Fatal("same-path waiter was not released")
	}
}

func openFixtureHistory(t *testing.T) (*DB, context.Context) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(testutil.RecycledTempDir(t), "history.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db, ctx
}

func TestKeysetBatchesAndFrozenGeneration(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	var mode string
	var sync int
	if err := db.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode %s: %v", mode, err)
	}
	if err := db.db.QueryRow("PRAGMA synchronous").Scan(&sync); err != nil || sync != 2 {
		t.Fatalf("sync %d: %v", sync, err)
	}
	const n = 40_000
	const batch = 79
	// A payload large enough to distinguish a batched scan from full-table retention.
	const fixtureSQL = `WITH RECURSIVE sample(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM sample WHERE n<?1)
INSERT INTO usage_events(id,event_key,app,ts_seconds,ts_nanos,model_raw,model_identity,identity_revision,
input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,observed_at_utc,observed_at_seconds,observed_at_nanos,parser_revision)
SELECT n, 'key-'||n,'codex',2,87,printf('%01024d',n),'model',1,'1','2','0','0','1970-01-01T00:00:02Z',2,87,3 FROM sample`
	if _, err := db.db.ExecContext(ctx, fixtureSQL, n); err != nil {
		t.Fatal(err)
	}
	snap, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	before, err := snap.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta(ctx, "generation", "1"); err != nil {
		t.Fatal(err)
	}
	if same, err := snap.Generation(ctx); err != nil || same != before {
		t.Fatalf("snapshot gen drifted: %d: %v", same, err)
	}
	fresh, err := db.Generation(ctx)
	if err != nil || fresh != 1 {
		t.Fatalf("new connection did not see generation: %d %v", fresh, err)
	}

	runtime.GC()
	var baseline, mem runtime.MemStats
	runtime.ReadMemStats(&baseline)
	var peak uint64
	var last int64
	if err := snap.ForEachRowBatchWindow(ctx, RowWindow{}, batch, func(rows []Row) error {
		if len(rows) == 0 || len(rows) > batch {
			return fmt.Errorf("batch contains %d entries", len(rows))
		}
		for _, r := range rows {
			last++
			if r.ID != last || r.TsSeconds != 2 || r.TsNanos != 87 {
				return fmt.Errorf("keyset missed/duplicated row %d after %d", r.ID, last-1)
			}
		}
		runtime.ReadMemStats(&mem)
		if mem.HeapAlloc > peak {
			peak = mem.HeapAlloc
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if last != n {
		t.Fatalf("scanned %d rows, expected %d", last, n)
	}
	t.Logf("batched %d rows, highest sample %d B vs start %d B", last, peak, baseline.HeapAlloc)
	if peak > baseline.HeapAlloc+24*1024*1024 {
		t.Fatal("heap retention not bounded by current batch")
	}
}

func writeTestEvent(step string, tokens uint64) EventWrite {
	ts := time.Unix(20, 10).UTC()
	session, source := "fixture", "C:/synthetic/one.db"
	key := "native|antigravity-cli|" + source + "|1|000000000000000" + step
	return EventWrite{EventKey: key, App: model.AntigravityCLI, TS: ts, ObservedAt: ts, ModelRaw: "fixture", ModelIdentity: "fixture",
		SessionID: &session, RecordID: &step, SourceFile: source, Tokens: model.TokenCounts{Input: tokens}, Precedence: NativeLog,
		Aliases: []EventAlias{{App: model.AntigravityCLI, Scheme: "antigravity-cli-step", Value: session + "|" + step}},
		Origins: []EventOrigin{{App: model.AntigravityCLI, Kind: "native_file", Key: key, ParserRevision: ParserRevision}}}
}

func TestAntigravityRetractionDoesNotReuseHighestRowID(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	a := writeTestEvent("1", 11)
	a.SourceFile = "C:/synthetic/one.db"
	if _, err := db.WriteCollected(ctx, []EventWrite{a}, nil); err != nil {
		t.Fatal(err)
	}
	var last int64
	if err := db.db.QueryRow("SELECT id FROM usage_events").Scan(&last); err != nil {
		t.Fatal(err)
	}
	summary, err := db.WriteCollected(ctx, nil, []EventRetraction{{StrongID: "fixture|1", SourceFile: a.SourceFile}})
	if err != nil || summary.Deleted != 1 {
		t.Fatalf("final observation not retired: %+v %v", summary, err)
	}
	if err := db.db.QueryRow("SELECT id FROM usage_events").Scan(new(int64)); err != sql.ErrNoRows {
		t.Fatalf("retired event still exists: %v", err)
	}
	b := writeTestEvent("2", 12)
	b.SourceFile = a.SourceFile
	if _, err := db.WriteCollected(ctx, []EventWrite{b}, nil); err != nil {
		t.Fatal(err)
	}
	var next int64
	if err := db.db.QueryRow("SELECT id FROM usage_events").Scan(&next); err != nil || next <= last {
		t.Fatalf("reused row ID %d after %d: %v", next, last, err)
	}
}

func TestOpenCreatesMissingHistoryParentDirectories(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "new", "nested", "history.db")
	ctx := context.Background()
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if current, err := db.Generation(ctx); err != nil || current != 0 {
		t.Fatalf("fresh history generation %d: %v", current, err)
	}
}

func TestScopeOfStatsScanMatchesRust(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	for _, stmt := range []string{
		"INSERT INTO usage_events(id,event_key,app,ts_seconds,ts_nanos,model_raw,model_identity,identity_revision,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,origin_rank,observed_at_utc,observed_at_seconds,observed_at_nanos,parser_revision) VALUES (1,'ccs-only-codex','codex',2,0,'m','m',1,'1','0','0','0',0,'1970-01-01T00:00:02Z',2,0,3),(2,'ccs-only-claude','claude-code',2,0,'m','m',1,'1','0','0','0',0,'1970-01-01T00:00:02Z',2,0,3),(3,'native-codex','codex',2,0,'m','m',1,'1','0','0','0',1,'1970-01-01T00:00:02Z',2,0,3)",
	} {
		if _, err := db.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	s, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var ids []int64
	if err := s.ForEachRowBatchWindow(ctx, RowWindow{}, 1, func(rows []Row) error {
		ids = append(ids, rows[0].ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ids) != "[2 3]" {
		t.Fatalf("CCS-only non-Claude detail counted in stats alongside daily rollups: %v", ids)
	}
}

func TestFutureSchemaInWALRejectedWithoutTouchingMain(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	writerDir := filepath.Join(root, "writer")
	path := filepath.Join(root, "input", "history.db")
	for _, dir := range []string{writerDir, filepath.Dir(path)} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writer := filepath.Join(writerDir, "history.db")
	db, err := Open(context.Background(), writer)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{"PRAGMA wal_autocheckpoint=0", "PRAGMA wal_checkpoint(TRUNCATE)", "PRAGMA user_version=99"} {
		if _, err := db.db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(writer + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Dir(path)
	before := historyFingerprints(t, dir)
	if len(before) != 2 {
		t.Fatalf("invalid offline history fixture: %v", before)
	}
	if version, err := sqliteengine.ReadFrozenUserVersion(path); err != nil || version != 99 {
		t.Fatalf("fixture's future version was not read from WAL: %d %v", version, err)
	}
	if db, err := Open(context.Background(), path); err == nil {
		db.Close()
		t.Fatal("opened future schema from its uncheckpointed WAL")
	} else if !strings.Contains(err.Error(), "99") {
		t.Fatalf("did not refuse the actual future schema: %v", err)
	}
	if after := historyFingerprints(t, dir); !maps.Equal(before, after) {
		t.Fatalf("offline future history changed: before %v after %v", before, after)
	}
}

type historyFileFingerprint struct {
	size   int64
	mtime  time.Time
	sha256 [32]byte
}

func historyFingerprints(t *testing.T, dir string) map[string]historyFileFingerprint {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]historyFileFingerprint, len(entries))
	for _, e := range entries {
		if e.Name() == "history.db-shm" {
			// The active fixture's SQLite writer owns the existing index.
			// Its lock marks aren't persistent main/WAL bytes.
			out[e.Name()] = historyFileFingerprint{}
			continue
		}
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = historyFileFingerprint{info.Size(), info.ModTime(), sha256.Sum256(raw)}
	}
	return out
}

func TestLatestHistoryReopensWithoutWaitingOnActiveWriter(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	if err := db.SetMeta(ctx, "generation", "42"); err != nil {
		t.Fatal(err)
	}
	writer, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, "UPDATE history_meta SET value='43' WHERE key='generation'"); err != nil {
		t.Fatal(err)
	}
	if _, err := sqliteengine.ReadFrozenUserVersion(db.Path()); !errors.Is(err, sqliteengine.ErrSharingViolation) {
		t.Fatalf("fixture did not hold a Windows writer: %v", err)
	}
	start := time.Now()
	reopened, err := Open(ctx, db.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	snapshot, err := reopened.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Errorf("reopen and snapshot waited on writer: %s", elapsed)
	} else {
		t.Logf("reopen and snapshot while other writer uncommitted: %s", elapsed)
	}
	if generation, err := snapshot.Generation(ctx); err != nil || generation != 42 {
		t.Fatalf("snapshot did not pin committed metadata: %d %v", generation, err)
	}
}

func TestActiveFutureHistoryFallbackDoesNotChangeMainOrWAL(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	for _, s := range []string{"PRAGMA wal_autocheckpoint=0", "PRAGMA wal_checkpoint(TRUNCATE)", "PRAGMA user_version=99"} {
		if _, err := db.db.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := sqliteengine.ReadFrozenUserVersion(db.Path()); !errors.Is(err, sqliteengine.ErrSharingViolation) {
		t.Fatalf("fixture did not require the SQLite read-only fallback: %v", err)
	}
	dir := filepath.Dir(db.Path())
	before := historyFingerprints(t, dir)
	if len(before) != 3 {
		t.Fatalf("fixture must already have main, WAL and SHM: %v", before)
	}
	if actual, err := Open(ctx, db.Path()); err == nil {
		actual.Close()
		t.Fatal("read-only fallback accepted a future committed version")
	} else if !strings.Contains(err.Error(), "99") {
		t.Fatalf("read-only fallback did not inspect the actual future schema: %v", err)
	}
	after := historyFingerprints(t, dir)
	if !maps.Equal(before, after) {
		t.Fatalf("fallback changed persistent bytes or directory entries: before %v after %v", before, after)
	}
}

func TestCollectedTimestampPersistsTheSignedRustUTCSpelling(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	ts := time.Date(-1, 2, 3, 4, 5, 6, 700000000, time.UTC)
	write := EventWrite{EventKey: "negative-year", App: model.ClaudeCode, TS: ts, ObservedAt: ts, ModelRaw: "fixture", ModelIdentity: "fixture",
		Tokens: model.TokenCounts{Input: 42}, Precedence: NativeLog}
	if _, err := db.WriteCollected(ctx, []EventWrite{write}, nil); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.db.QueryRowContext(ctx, "SELECT observed_at_utc FROM usage_events WHERE id=1").Scan(&stored); err != nil || stored != "-000001-02-03T04:05:06.7Z" {
		t.Fatalf("Rust UTC display was not preserved: %q %v", stored, err)
	}
}
