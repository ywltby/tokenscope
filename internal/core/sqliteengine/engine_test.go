package sqliteengine_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

const (
	rowCount  = 100_000
	batchSize = 1024
	scanLimit = 500 * time.Millisecond
	heapLimit = 256 << 20
)

func TestSQLiteEngineWithSqlcFullSyncFrozenTxVacuumAndReadOnlySnapshot(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(fixtureDir(t), "history.db")
	rw := openWriter(t, dbPath)
	rw.SetMaxIdleConns(0)
	for i := 0; i < 2; i++ {
		conn, err := rw.Conn(ctx)
		if err != nil {
			t.Fatalf("new physical writer: %v", err)
		}
		verifyWriterPragmas(t, conn)
		if err := conn.Close(); err != nil {
			t.Fatalf("close writer: %v", err)
		}
	}
	rw.SetMaxIdleConns(1)
	createProbe(t, rw)
	if _, err := rw.ExecContext(ctx, `CREATE VIEW v_meta AS SELECT key, value FROM history_meta`); err != nil {
		t.Fatalf("create view: %v", err)
	}
	q := sqlcgen.New(rw)
	if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: "generation", Value: "1"}); err != nil {
		t.Fatalf("sqlc upsert: %v", err)
	}

	ro, err := sqliteengine.OpenReadOnly(dbPath, 5*time.Second)
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	defer ro.Close()
	checkPragma(t, ro, "query_only", 1)
	checkPragma(t, ro, "busy_timeout", 5000)
	snapTx, err := sqliteengine.BeginFrozenReadTx(ctx, ro)
	if err != nil {
		t.Fatalf("begin frozen tx: %v", err)
	}
	defer snapTx.Rollback()
	snapQ := sqlcgen.New(ro).WithTx(snapTx)
	// Commit after Begin, before the first user query, to check eager snapshot pinning.
	if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: "generation", Value: "2"}); err != nil {
		t.Fatalf("concurrent write: %v", err)
	}
	if v, err := snapQ.GetMeta(ctx, "generation"); err != nil || v != "1" {
		t.Fatalf("frozen snapshot generation = %q, err=%v, want 1", v, err)
	}

	srcDir := filepath.Join(fixtureDir(t), "archive's-\u5907\u4efd")
	if err := os.Mkdir(srcDir, 0700); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(srcDir, "history.db.backup-v6")
	if err := sqliteengine.VacuumInto(ctx, rw, bak); err != nil {
		t.Fatalf("vacuum into: %v", err)
	}
	before := fingerprint(t, srcDir)
	raw, err := os.ReadFile(bak)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	unchanged := sha256.Sum256(raw)
	mem, err := sqliteengine.OpenSnapshotReadOnly(raw)
	if err != nil {
		t.Fatalf("open readonly snapshot: %v", err)
	}
	defer mem.Close()
	// This trusted query is repeated against the same-name virtual-table fixture.
	got, err := mem.QueryString(generationQuery)
	if err != nil || got != "2" {
		t.Fatalf("snapshot generation = %q, err=%v, want 2", got, err)
	}
	var extended sqlite3.ExtendedErrorCode
	err = mem.Exec(`INSERT INTO history_meta VALUES ('x', 'y')`)
	if !errors.As(err, &extended) || extended != sqlite3.READONLY.ExtendedCode() {
		t.Fatalf("snapshot write err = %v, extended=%d, want exactly SQLITE_READONLY (8)", err, extended)
	}
	if kind, err := mem.QueryString(`SELECT type FROM sqlite_schema WHERE name = 'v_meta'`); err != nil || kind != "view" {
		t.Fatalf("view missing from fixture: type=%q, err=%v", kind, err)
	}
	if _, err := mem.QueryString(`SELECT value FROM v_meta WHERE key = 'generation'`); err == nil {
		t.Fatal("disabled view unexpectedly succeeded")
	}
	if _, err := mem.QueryString(`SELECT value FROM json_each('[1]')`); err == nil {
		t.Fatal("table-valued virtual table bypassed PREPARE_NO_VTAB")
	}
	if err := mem.Close(); err != nil {
		t.Fatalf("close snapshot: %v", err)
	}
	if after := fingerprint(t, srcDir); after != before {
		t.Fatalf("snapshot source changed: before %s, after %s", before, after)
	}
	if sha256.Sum256(raw) != unchanged {
		t.Fatal("snapshot changed caller-owned image bytes")
	}
	t.Log("read back generation=2; INSERT returned SQLITE_READONLY; view and table-valued virtual table rejected; source unchanged")
}

const generationQuery = `SELECT value FROM history_meta WHERE key = 'generation'`

type pragmaReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkPragma[T comparable](t testing.TB, db pragmaReader, name string, want T) {
	t.Helper()
	var got T
	if err := db.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&got); err != nil || got != want {
		t.Fatalf("PRAGMA %s = %v, err=%v, want %v", name, got, err, want)
	}
}

func verifyWriterPragmas(t testing.TB, db pragmaReader) {
	t.Helper()
	checkPragma(t, db, "journal_mode", "wal")
	checkPragma(t, db, "synchronous", 2)
	checkPragma(t, db, "foreign_keys", 1)
	checkPragma(t, db, "busy_timeout", 5000)
	t.Log("verified new physical writer: journal_mode=wal synchronous=2 foreign_keys=1 busy_timeout=5000")
}

func openWriter(t testing.TB, path string) *sql.DB {
	t.Helper()
	db, err := sqliteengine.OpenReadWrite(path, 5*time.Second)
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close rw: %v", err)
		}
	})
	if count := db.Stats().MaxOpenConnections; count != 1 {
		t.Fatalf("writer pool limit=%d, want one connection", count)
	}
	return db
}

func createProbe(t testing.TB, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE history_meta (key TEXT PRIMARY KEY NOT NULL, value TEXT NOT NULL)`); err != nil {
		t.Fatalf("create probe table: %v", err)
	}
}

func seedProbe(t testing.TB, db *sql.DB) *sqlcgen.Queries {
	t.Helper()
	createProbe(t, db)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	q := sqlcgen.New(tx)
	for i := 1; i <= rowCount; i++ {
		if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: fmt.Sprintf("%06d", i), Value: "synthetic"}); err != nil {
			t.Fatalf("seed row %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return sqlcgen.New(db)
}

func scanProbe(t testing.TB, q *sqlcgen.Queries) {
	t.Helper()
	ctx := context.Background()
	after := ""
	n := 0
	for {
		rows, err := q.ListMetaAfter(ctx, sqlcgen.ListMetaAfterParams{AfterKey: after, BatchSize: batchSize})
		if err != nil {
			t.Fatalf("scan batch after %q: %v", after, err)
		}
		if len(rows) > batchSize {
			t.Fatalf("scan returned %d rows, limit %d", len(rows), batchSize)
		}
		for _, row := range rows {
			if row.Key <= after || row.Value != "synthetic" {
				t.Fatalf("wrong row after %q: %+v", after, row)
			}
			after = row.Key
		}
		n += len(rows)
		if len(rows) < batchSize {
			break
		}
	}
	if n != rowCount || after != "100000" {
		t.Fatalf("scan got %d rows through %q, want %d through 100000", n, after, rowCount)
	}
}

func BenchmarkHistory100kRows(b *testing.B) {
	db := openWriter(b, filepath.Join(fixtureDir(b), "history.db"))
	verifyWriterPragmas(b, db)
	q := seedProbe(b, db)
	scanProbe(b, q)
	b.ReportAllocs()
	for b.Loop() {
		scanProbe(b, q)
	}
	elapsed := b.Elapsed() / time.Duration(b.N)
	if elapsed >= scanLimit {
		b.Fatalf("100k WAL+FULL scan averaged %s, want < %s", elapsed, scanLimit)
	}
	b.ReportMetric(float64(elapsed)/float64(time.Millisecond), "ms/scan")
}

func TestHistory100kRowsHeapPeak(t *testing.T) {
	// Run in a fresh test process separately from BenchmarkHistory100kRows.
	path := filepath.Join(fixtureDir(t), "history.db")
	all := startHeapSample()
	defer all.stop()
	db := openWriter(t, path)
	verifyWriterPragmas(t, db)
	initialized := all.read()
	q := seedProbe(t, db)
	all.read()
	scanProbe(t, q)
	all.read()

	runtime.GC()
	warm := all.read()
	scan := startHeapSample()
	defer scan.stop()
	scanProbe(t, q)
	scanEnd := scan.read()
	scan.stop()
	all.observe(scan.peak.Load())
	all.stop()
	peak := all.peak.Load()
	if scanPeak := scan.peak.Load(); scanPeak > warm.HeapAlloc {
		t.Logf("warm_scan_heap_peak_delta=%d B (reference: <=64 MiB)", scanPeak-warm.HeapAlloc)
	} else {
		t.Log("warm_scan_heap_peak_delta=0 B (reference: <=64 MiB)")
	}
	t.Logf("driver_initialized_heap=%d B warm_heap_baseline=%d B full_heap_peak=%d B process_TotalAlloc=%d B warm_scan_TotalAlloc_delta=%d B",
		initialized.HeapAlloc, warm.HeapAlloc, peak, scanEnd.TotalAlloc, scanEnd.TotalAlloc-warm.TotalAlloc)
	if peak > heapLimit {
		t.Fatalf("single-connection 100k WAL+FULL HeapAlloc peak %d B exceeds %d B", peak, heapLimit)
	}
}

type heapSample struct {
	peak   atomic.Uint64
	finish chan struct{}
	done   chan struct{}
}

func startHeapSample() *heapSample {
	s := &heapSample{finish: make(chan struct{}), done: make(chan struct{})}
	s.read()
	go func() {
		defer close(s.done)
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-s.finish:
				return
			case <-tick.C:
				s.read()
			}
		}
	}()
	return s
}

func (s *heapSample) observe(value uint64) {
	for old := s.peak.Load(); value > old; old = s.peak.Load() {
		if s.peak.CompareAndSwap(old, value) {
			break
		}
	}
}

func (s *heapSample) read() runtime.MemStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	s.observe(m.HeapAlloc)
	return m
}

func (s *heapSample) stop() {
	select {
	case <-s.finish:
	default:
		close(s.finish)
	}
	<-s.done
}

func fingerprint(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	var res strings.Builder
	fmt.Fprintf(&res, "directory mtime %d\n", info.ModTime().UnixNano())
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("unexpected snapshot fixture entry %s", entry.Name())
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&res, "%s %d %d %x\n", entry.Name(), info.Size(), info.ModTime().UnixNano(), sha256.Sum256(raw))
	}
	return res.String()
}

func fixtureDir(t testing.TB) string {
	t.Helper()
	// Use the repository's existing verified recycling facility. testing.TempDir
	// would permanently delete these fixtures on process exit.
	repo, err := filepath.EvalSymlinks(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	repo, err = filepath.Abs(repo)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(repo, "target")
	if err := os.Mkdir(output, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(output)
	if err != nil || !strings.EqualFold(parent, output) {
		t.Fatalf("refusing redirected fixture parent %s: got %q, err=%v", output, parent, err)
	}
	dir, err := os.MkdirTemp(parent, "tokenscope-go-sqlite-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("retained failing SQLite fixture: %s", dir)
			return
		}
		recycle := `from pathlib import Path
import sys
sys.path.insert(0, str(Path.cwd() / "scripts"))
from run_rust_tests import _cleanup
_cleanup(Path(sys.argv[1]), Path(sys.argv[2]))
print("Verified Windows Recycle Bin entry:", sys.argv[1])
`
		cmd := exec.Command("python", "-B", "-X", "utf8", "-c", recycle, dir, parent)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("recycle failed (retain fixture %s): %v\n%s", dir, err, out)
			return
		}
		t.Log(strings.TrimSpace(string(out)))
	})
	return dir
}
