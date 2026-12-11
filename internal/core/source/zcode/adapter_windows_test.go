//go:build windows

package zcode

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

type fixtureMember struct {
	Modified time.Time
	Hash     [32]byte
}

// PeakWorkingSetSize is the third member of Win32 PROCESS_MEMORY_COUNTERS.
// This is the package test process high-water mark, including fixture setup.
func peakWorkingSet(t *testing.T) uintptr {
	t.Helper()
	var counters struct {
		Size, PageFaultCount uint32
		PeakWorkingSet       uintptr
		Other                [7]uintptr
	}
	counters.Size = uint32(unsafe.Sizeof(counters))
	read := windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")
	ok, _, err := read.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&counters)), uintptr(counters.Size))
	if ok == 0 {
		t.Fatalf("process working set: %v", err)
	}
	return counters.PeakWorkingSet
}

func TestZCodeResourceEnvelope(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for _, sample := range []struct{ name, extra string }{
		{"small", ""},
		{"large", `INSERT INTO message VALUES ('unused',zeroblob(33554432));
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<10000)
		INSERT INTO model_usage SELECT printf('scale-%d',i),'s','scale',1700000000123,'completed',100,2,50,10,0,'l' FROM n;`},
	} {
		t.Run(sample.name, func(t *testing.T) {
			path := filepath.Join(root, sample.name+".sqlite")
			createFixture(t, path, fixtureDDL(t)+sample.extra)
			runtime.GC()
			var coldStats, hotStats sqliteengine.CaptureStats
			start := time.Now()
			got, err := readLedger(t.Context(), path, "", MaxRoundEvents, MaxRoundBytes, &coldStats)
			if err != nil {
				t.Fatal(err)
			}
			duration := time.Since(start)
			start = time.Now()
			hot, err := readLedger(t.Context(), path, "", MaxRoundEvents, MaxRoundBytes, &hotStats)
			if err != nil || *hot.ContentSHA256 != *got.ContentSHA256 {
				t.Fatalf("ledger projection changed: %v", err)
			}
			hotDuration := time.Since(start)
			if coldStats.Opened != 1 || hotStats.Opened != 1 || coldStats.BytesRead == 0 || hotStats.BytesRead != coldStats.BytesRead {
				t.Fatalf("uncounted I/O: %+v %+v", coldStats, hotStats)
			}
			if sample.name == "large" && uint64(coldStats.BytesRead) >= got.SizeBytes/4 {
				t.Fatalf("read unrelated conversation pages: read=%d file=%d", coldStats.BytesRead, got.SizeBytes)
			}
			t.Logf("rows=%d size_bytes=%d staged_bytes=%d cold=%v cold_guard=%v hot=%v hot_guard=%v hot_read_bytes=%d peak_capture_buffers=%d peak_process_working_set=%d", len(got.Events), got.SizeBytes, got.StagedBytes, duration, coldStats.GuardDuration, hotDuration, hotStats.GuardDuration, hotStats.BytesRead, coldStats.PeakBytes, peakWorkingSet(t))
		})
	}
}

func fixtureState(t *testing.T, dir string) map[string]fixtureMember {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	state := make(map[string]fixtureMember)
	for _, entry := range list {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		state[entry.Name()] = fixtureMember{info.ModTime(), sha256.Sum256(raw)}
	}
	return state
}

func TestWALChangesAndSourceZeroWrites(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	writer := filepath.Join(root, "writer.sqlite")
	createFixture(t, writer, fixtureDDL(t))
	conn, err := sqlite3.Open(writer)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "source")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "db.sqlite")
	copyMember := func(suffix string) {
		t.Helper()
		data, err := os.ReadFile(writer + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	copyMember("")
	first, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil || len(first.Events) != 2 || !first.Running {
		t.Fatalf("base: %+v %v", first, err)
	}
	if err := conn.Exec("UPDATE model_usage SET status='completed' WHERE id='B'"); err != nil {
		t.Fatal(err)
	}
	copyMember("-wal")
	before := fixtureState(t, dir)
	got, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil || got.Running || len(got.Events) != 3 || *first.ContentSHA256 == *got.ContentSHA256 {
		t.Fatalf("WAL-only: %+v %v", got, err)
	}
	if len(before) != 2 || !reflect.DeepEqual(before, fixtureState(t, dir)) {
		t.Fatal("reader changed a source or created SHM")
	}
	w, err := os.OpenFile(path+"-wal", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes); !errors.Is(err, sqliteengine.ErrSharingViolation) {
		_ = w.Close()
		t.Fatalf("writer still open: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes); err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	copyMember("")
	copyMember("-wal")
	after, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil || !reflect.DeepEqual(got.Events, after.Events) {
		t.Fatalf("after checkpoint: %+v %v", after, err)
	}
}

func copyLedgerFixture(t *testing.T, from, to string, suffixes ...string) {
	t.Helper()
	for _, suffix := range suffixes {
		raw, err := os.ReadFile(from + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to+suffix, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// A separate synthetic copy lets SQLite rebuild its own WAL index without
// changing the fixture we pass to the production read-only adapter.
func checkNativeLedger(t *testing.T, path string, count, tokens int64) {
	t.Helper()
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stmt, _, err := conn.Prepare(`SELECT (SELECT integrity_check FROM pragma_integrity_check),
		count(*), sum(input_tokens + output_tokens)
		FROM model_usage
		WHERE status IN ('completed', 'cancelled', 'error') AND input_tokens + output_tokens > 0;`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	if !stmt.Step() {
		t.Fatalf("no native SQLite result: %v", stmt.Err())
	}
	if integrity, rows, sum := stmt.ColumnText(0), stmt.ColumnInt64(1), stmt.ColumnInt64(2); integrity != "ok" || rows != count || sum != tokens {
		t.Fatalf("native SQLite integrity=%q requests=%d tokens=%d, want ok/%d/%d", integrity, rows, sum, count, tokens)
	}
}

func checkReadOnlyLedger(t *testing.T, path string, count int, tokens uint64) {
	t.Helper()
	dir := filepath.Dir(path)
	before := fixtureState(t, dir)
	got, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
	if err != nil {
		t.Fatal(err)
	}
	var sum uint64
	for _, event := range got.Events {
		sum += event.InputTokens + event.OutputTokens + event.CacheReadTokens + event.CacheWriteTokens
	}
	if len(got.Events) != count || sum != tokens {
		t.Fatalf("adapter requests=%d tokens=%d, want %d/%d", len(got.Events), sum, count, tokens)
	}
	if len(before) != 2 || !reflect.DeepEqual(before, fixtureState(t, dir)) {
		t.Fatal("reader changed the synthetic source or created a sidecar")
	}
}

func TestLedgerReadsCommittedWALBeforeRolledBackTail(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	writer := filepath.Join(root, "writer.sqlite")
	createFixture(t, writer, fixtureDDL(t))
	conn, err := sqlite3.Open(writer)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Config(sqlite3.DBCONFIG_NO_CKPT_ON_CLOSE, true); err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(`
		PRAGMA journal_mode=WAL;
		PRAGMA wal_autocheckpoint=0;
		PRAGMA cache_size=8;
		PRAGMA cache_spill=ON;
		UPDATE session SET title='committed prefix' WHERE id='s';
		BEGIN;
		UPDATE model_usage SET input_tokens=999999 WHERE id='A';
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<96)
		INSERT INTO message SELECT printf('rolled-back-%d', i), zeroblob(8192) FROM n;
		ROLLBACK;
		UPDATE model_usage SET status='completed', output_tokens=101 WHERE id='B';
	`); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if wal, err := os.Stat(writer + "-wal"); err != nil || wal.Size() < 64<<10 {
		t.Fatalf("rolled back transaction did not leave a spilled WAL tail: info=%v err=%v", wal, err)
	}
	dir := filepath.Join(root, "source")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path, oracle := filepath.Join(dir, "db.sqlite"), filepath.Join(root, "native.sqlite")
	copyLedgerFixture(t, writer, path, "", "-wal")
	copyLedgerFixture(t, writer, oracle, "", "-wal")
	checkNativeLedger(t, oracle, 3, 2244)
	checkReadOnlyLedger(t, path, 3, 2244)
}

func TestLedgerReadsAfterPersistentJournalHeaderIsCleared(t *testing.T) {
	for _, tc := range []struct {
		name, pragma string
		limit        int
	}{
		{name: "full_header"},
		{name: "truncated_by_size_limit", pragma: "PRAGMA journal_size_limit=13;", limit: 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			dir := filepath.Join(root, "source")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "db.sqlite")
			createFixture(t, path, "PRAGMA journal_mode=PERSIST;"+tc.pragma+fixtureDDL(t))
			journal, err := os.ReadFile(path + "-journal")
			var cleared [28]byte
			headerSize := min(len(journal), len(cleared))
			if err != nil || (tc.limit == 0 && len(journal) <= len(cleared)) || (tc.limit != 0 && len(journal) != tc.limit) ||
				!bytes.Equal(journal[:headerSize], cleared[:headerSize]) {
				t.Fatalf("SQLite did not leave the expected cleared journal after close: len=%d limit=%d err=%v", len(journal), tc.limit, err)
			}
			oracle := filepath.Join(root, "native.sqlite")
			copyLedgerFixture(t, path, oracle, "", "-journal")
			checkNativeLedger(t, oracle, 2, 1143)
			checkReadOnlyLedger(t, path, 2, 1143)
			writer, err := os.OpenFile(path+"-journal", os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			if _, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes); !errors.Is(err, sqliteengine.ErrSharingViolation) {
				t.Fatalf("an open rollback-journal writer was not rejected: %v", err)
			}
		})
	}
}

func TestLedgerDigestIgnoresUnrelatedGrowthAndDetectsSameMetadataEdit(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "digest.sqlite")
	createFixture(t, path, fixtureDDL(t)+"UPDATE model_usage SET status='completed' WHERE id='B'")
	read := func() Result {
		t.Helper()
		r, err := readFixture(t, path, MaxRoundEvents, MaxRoundBytes)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := read()
	createFixture(t, path, "INSERT INTO message VALUES ('unused', zeroblob(1048576))")
	unrelated := read()
	if *unrelated.ContentSHA256 != *first.ContentSHA256 || unrelated.SizeBytes <= first.SizeBytes {
		t.Fatal("unrelated file growth changed the ledger fingerprint")
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	createFixture(t, path, "UPDATE model_usage SET input_tokens=950 WHERE id='A'")
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	corrected := read()
	if *corrected.ContentSHA256 == *unrelated.ContentSHA256 || corrected.SizeBytes != unrelated.SizeBytes {
		t.Fatal("same-size, same-mtime ledger correction was not detected")
	}
}
