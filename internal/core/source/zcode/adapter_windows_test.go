//go:build windows

package zcode

import (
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
			cold, err := sqliteengine.FreezeReadOnly(path, MaxSnapshotBytes, sqliteengine.FreezeOptions{ExactPath: true, Stats: &coldStats})
			if err != nil {
				t.Fatal(err)
			}
			got, err := Parse(t.Context(), cold, MaxRoundEvents, MaxRoundBytes)
			if err != nil {
				t.Fatal(err)
			}
			duration := time.Since(start)
			start = time.Now()
			hot, err := sqliteengine.FreezeReadOnly(path, MaxSnapshotBytes, sqliteengine.FreezeOptions{ExactPath: true, Stats: &hotStats})
			if err != nil || hot.Digest() != cold.Digest() {
				t.Fatalf("capture differs: %v", err)
			}
			hotDuration := time.Since(start)
			// A short warm capture can finish within one Windows clock tick.
			if coldStats.Opened != 1 || hotStats.Opened != 1 ||
				uint64(coldStats.BytesRead) != cold.SizeBytes() || hotStats.BytesRead != coldStats.BytesRead {
				t.Fatalf("uncounted I/O: %+v %+v", coldStats, hotStats)
			}
			t.Logf("rows=%d size_bytes=%d staged_bytes=%d cold=%v cold_guard=%v hot=%v hot_guard=%v hot_read_bytes=%d peak_capture_buffers=%d peak_process_working_set=%d", len(got.Events), cold.SizeBytes(), got.StagedBytes, duration, coldStats.GuardDuration, hotDuration, hotStats.GuardDuration, hotStats.BytesRead, coldStats.PeakBytes, peakWorkingSet(t))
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
	if _, err := Freeze(t.Context(), path, ""); !errors.Is(err, sqliteengine.ErrSharingViolation) {
		_ = w.Close()
		t.Fatalf("writer still open: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Freeze(t.Context(), path, ""); err != nil {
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

func TestSnapshotAndRowBudgets(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "large.sqlite")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, MaxSnapshotBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := Freeze(t.Context(), path, ""); !errors.Is(err, sqliteengine.ErrSnapshotTooLarge) {
		t.Fatalf("oversized source: %v", err)
	} else {
		var detail *sqliteengine.SnapshotLimitError
		if !errors.As(err, &detail) || detail.Actual != uint64(MaxSnapshotBytes+1) || detail.Limit != uint64(MaxSnapshotBytes) {
			t.Fatalf("oversized source lacks quantitative diagnostic: %v", err)
		}
	}
}
