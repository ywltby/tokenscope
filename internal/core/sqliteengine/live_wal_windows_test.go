//go:build windows

package sqliteengine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func queryItemCountAndSum(snap *sqliteengine.Snapshot) (count, sum int64, err error) {
	err = snap.ForEachRow("SELECT COUNT(*), COALESCE(SUM(v), 0) FROM items", nil, func(stmt *sqlite3.Stmt) error {
		count = stmt.ColumnInt64(0)
		sum = stmt.ColumnInt64(1)
		return nil
	})
	return count, sum, err
}

func TestLiveWALReadsWhileSQLiteWriterHoldsDatabaseOpen(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	path := filepath.Join(dir, "live.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, v INTEGER NOT NULL);
		INSERT INTO items (id, v) VALUES (1, 10), (2, 20), (3, 30);`); err != nil {
		t.Fatal(err)
	}

	// Default (AllowLiveWAL: false) must preserve existing strict rejection.
	if _, err := sqliteengine.FreezeReadOnly(path, 16<<20, sqliteengine.FreezeOptions{}); !errors.Is(err, sqliteengine.ErrSharingViolation) {
		t.Fatalf("default FreezeReadOnly on open WAL writer = %v, want ErrSharingViolation", err)
	}
	err = sqliteengine.WithProtectedSnapshot(t.Context(), path, sqliteengine.FreezeOptions{ExactPath: true}, func(*sqliteengine.Snapshot, sqliteengine.ProtectedSnapshotInfo) error {
		return nil
	})
	if !errors.Is(err, sqliteengine.ErrSharingViolation) {
		t.Fatalf("default WithProtectedSnapshot on open WAL writer = %v, want ErrSharingViolation", err)
	}

	// AllowLiveWAL: true succeeds for WithProtectedSnapshot.
	var pagedCount, pagedSum int64
	err = sqliteengine.WithProtectedSnapshot(t.Context(), path, sqliteengine.FreezeOptions{
		ExactPath:    true,
		AllowLiveWAL: true,
	}, func(s *sqliteengine.Snapshot, info sqliteengine.ProtectedSnapshotInfo) error {
		if info.Key == "" || info.SizeBytes == 0 {
			t.Fatalf("unexpected ProtectedSnapshotInfo: %+v", info)
		}
		var qErr error
		pagedCount, pagedSum, qErr = queryItemCountAndSum(s)
		return qErr
	})
	if err != nil || pagedCount != 3 || pagedSum != 60 {
		t.Fatalf("WithProtectedSnapshot(AllowLiveWAL) = (%d, %d, %v), want (3, 60, nil)", pagedCount, pagedSum, err)
	}

	// AllowLiveWAL: true succeeds for FreezeReadOnlyContext and releases locks before Open.
	frozen, err := sqliteengine.FreezeReadOnlyContext(t.Context(), path, 16<<20, sqliteengine.FreezeOptions{
		ExactPath:    true,
		AllowLiveWAL: true,
	})
	if err != nil {
		t.Fatalf("FreezeReadOnlyContext(AllowLiveWAL) failed: %v", err)
	}
	if frozen.Key() == "" || frozen.Digest() == "" {
		t.Fatalf("missing key/digest on live frozen snapshot: key=%q digest=%q", frozen.Key(), frozen.Digest())
	}
	snap, err := frozen.Open()
	if err != nil {
		t.Fatalf("frozen.Open failed: %v", err)
	}
	defer snap.Close()
	frozenCount, frozenSum, err := queryItemCountAndSum(snap)
	if err != nil || frozenCount != 3 || frozenSum != 60 {
		t.Fatalf("FreezeReadOnlyContext(AllowLiveWAL) = (%d, %d, %v), want (3, 60, nil)", frozenCount, frozenSum, err)
	}

	// Subsequent writer commit sees no lingering locks and becomes visible on next read.
	if _, err := db.Exec(`INSERT INTO items (id, v) VALUES (4, 40)`); err != nil {
		t.Fatalf("writer blocked after live snapshot: %v", err)
	}
	err = sqliteengine.WithProtectedSnapshot(t.Context(), path, sqliteengine.FreezeOptions{
		ExactPath:    true,
		AllowLiveWAL: true,
	}, func(s *sqliteengine.Snapshot, _ sqliteengine.ProtectedSnapshotInfo) error {
		var qErr error
		pagedCount, pagedSum, qErr = queryItemCountAndSum(s)
		return qErr
	})
	if err != nil || pagedCount != 4 || pagedSum != 100 {
		t.Fatalf("second live read = (%d, %d, %v), want (4, 100, nil)", pagedCount, pagedSum, err)
	}
}

func TestLiveWALConcurrentWritesAndAutoCheckpoints(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	path := filepath.Join(dir, "stress.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA wal_autocheckpoint=8;
		CREATE TABLE items (id INTEGER PRIMARY KEY, v INTEGER NOT NULL, pad TEXT NOT NULL);`); err != nil {
		t.Fatal(err)
	}

	const totalCommits = 60
	var writerErr atomic.Pointer[error]
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		pad := string(make([]byte, 512))
		for i := 1; i <= totalCommits; i++ {
			tx, err := db.Begin()
			if err != nil {
				writerErr.Store(&err)
				return
			}
			// Two rows per transaction verify atomicity (count is always even).
			if _, err := tx.Exec(`INSERT INTO items (id, v, pad) VALUES (?, ?, ?), (?, ?, ?)`,
				2*i-1, i, pad, 2*i, i, pad); err != nil {
				_ = tx.Rollback()
				writerErr.Store(&err)
				return
			}
			if err := tx.Commit(); err != nil {
				writerErr.Store(&err)
				return
			}
			if i%15 == 0 {
				_, _ = db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
			}
		}
	}()

	var lastCount int64
	reads := 0
	for reads < 24 {
		var count, sum int64
		if reads%2 == 0 {
			err := sqliteengine.WithProtectedSnapshot(t.Context(), path, sqliteengine.FreezeOptions{
				ExactPath:    true,
				AllowLiveWAL: true,
			}, func(s *sqliteengine.Snapshot, _ sqliteengine.ProtectedSnapshotInfo) error {
				var qErr error
				count, sum, qErr = queryItemCountAndSum(s)
				return qErr
			})
			if err != nil {
				t.Fatalf("concurrent paged live read #%d failed: %v", reads, err)
			}
		} else {
			frozen, err := sqliteengine.FreezeReadOnlyContext(t.Context(), path, 32<<20, sqliteengine.FreezeOptions{
				ExactPath:    true,
				AllowLiveWAL: true,
			})
			if err != nil {
				t.Fatalf("concurrent frozen live read #%d failed: %v", reads, err)
			}
			snap, err := frozen.Open()
			if err != nil {
				t.Fatalf("concurrent frozen Open #%d failed: %v", reads, err)
			}
			count, sum, err = queryItemCountAndSum(snap)
			if closeErr := snap.Close(); err != nil || closeErr != nil {
				t.Fatalf("concurrent frozen query #%d failed: %v %v", reads, err, closeErr)
			}
		}
		if count%2 != 0 {
			t.Fatalf("torn transaction observed: odd count=%d sum=%d", count, sum)
		}
		k := count / 2
		wantSum := k * (k + 1)
		if sum != wantSum {
			t.Fatalf("inconsistent snapshot at count=%d: sum=%d want=%d", count, sum, wantSum)
		}
		if count < lastCount {
			t.Fatalf("snapshot regressed: count=%d < last=%d", count, lastCount)
		}
		lastCount = count
		reads++
		if count == 2*totalCommits {
			break
		}
	}
	wg.Wait()
	if errPtr := writerErr.Load(); errPtr != nil {
		t.Fatalf("writer failed during concurrent live reads: %v", *errPtr)
	}
	// Final read sees all committed transactions.
	var finalCount, finalSum int64
	err = sqliteengine.WithProtectedSnapshot(t.Context(), path, sqliteengine.FreezeOptions{
		ExactPath:    true,
		AllowLiveWAL: true,
	}, func(s *sqliteengine.Snapshot, _ sqliteengine.ProtectedSnapshotInfo) error {
		var qErr error
		finalCount, finalSum, qErr = queryItemCountAndSum(s)
		return qErr
	})
	if err != nil || finalCount != 2*totalCommits || finalSum != totalCommits*(totalCommits+1) {
		t.Fatalf("final concurrent live read = (%d, %d, %v), want (%d, %d, nil)",
			finalCount, finalSum, err, 2*totalCommits, totalCommits*(totalCommits+1))
	}
}

func TestLiveWALRejectsBareWriteHandleHotJournalAndBlockedCheckpoint(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	path := filepath.Join(dir, "busy.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, v INTEGER NOT NULL); INSERT INTO items VALUES (1, 7);`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 1. Bare write handle with no active -wal/-shm still returns ErrSharingViolation.
	bare, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = sqliteengine.WithProtectedSnapshot(t.Context(), path, sqliteengine.FreezeOptions{
		ExactPath:      true,
		AllowLiveWAL:   true,
		LiveWALTimeout: 120 * time.Millisecond,
	}, func(*sqliteengine.Snapshot, sqliteengine.ProtectedSnapshotInfo) error { return nil })
	_ = bare.Close()
	if !errors.Is(err, sqliteengine.ErrSharingViolation) {
		t.Fatalf("bare write handle got %v, want ErrSharingViolation", err)
	}

	// 2. Non-empty rollback journal returns ErrHotJournal even with AllowLiveWAL.
	journalPath := path + "-journal"
	if err := os.WriteFile(journalPath, []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}, 0600); err != nil {
		t.Fatal(err)
	}
	err = sqliteengine.WithProtectedSnapshot(t.Context(), path, sqliteengine.FreezeOptions{
		ExactPath:      true,
		AllowLiveWAL:   true,
		LiveWALTimeout: 120 * time.Millisecond,
	}, func(*sqliteengine.Snapshot, sqliteengine.ProtectedSnapshotInfo) error { return nil })
	_ = os.Remove(journalPath)
	if !errors.Is(err, sqliteengine.ErrHotJournal) {
		t.Fatalf("hot journal got %v, want ErrHotJournal", err)
	}

	// 3. Exclusive WAL_CKPT_LOCK held longer than LiveWALTimeout returns ErrSharingViolation,
	//    and canceled context returns context.Canceled immediately.
	db, err = sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO items VALUES (2, 8)`); err != nil {
		t.Fatal(err)
	}
	shmHandle, err := os.OpenFile(path+"-shm", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer shmHandle.Close()
	var ov windows.Overlapped
	ov.Offset = 121 // WAL_CKPT_LOCK
	if err := windows.LockFileEx(windows.Handle(shmHandle.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ov); err != nil {
		t.Fatalf("failed to lock WAL_CKPT_LOCK for contention test: %v", err)
	}
	defer windows.UnlockFileEx(windows.Handle(shmHandle.Fd()), 0, 1, 0, &ov)

	start := time.Now()
	err = sqliteengine.WithProtectedSnapshot(t.Context(), path, sqliteengine.FreezeOptions{
		ExactPath:      true,
		AllowLiveWAL:   true,
		LiveWALTimeout: 120 * time.Millisecond,
	}, func(*sqliteengine.Snapshot, sqliteengine.ProtectedSnapshotInfo) error { return nil })
	if !errors.Is(err, sqliteengine.ErrSharingViolation) {
		t.Fatalf("blocked WAL_CKPT_LOCK got %v, want ErrSharingViolation", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("LiveWALTimeout not bounded: took %v", elapsed)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	err = sqliteengine.WithProtectedSnapshot(ctx, path, sqliteengine.FreezeOptions{
		ExactPath:      true,
		AllowLiveWAL:   true,
		LiveWALTimeout: 5 * time.Second,
	}, func(*sqliteengine.Snapshot, sqliteengine.ProtectedSnapshotInfo) error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled live WAL wait got %v, want context.DeadlineExceeded", err)
	}
}

func TestLiveWALEnforcesSecurityNativeParentAndSizeLimit(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	convDir := filepath.Join(root, "conversations")
	if err := os.Mkdir(convDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(convDir, "sess.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, v INTEGER NOT NULL); INSERT INTO items VALUES (1, 99);`); err != nil {
		t.Fatal(err)
	}

	// 1. Authorized NativeParent succeeds on live WAL.
	frozen, err := sqliteengine.FreezeReadOnlyContext(t.Context(), path, 16<<20, sqliteengine.FreezeOptions{
		NativeParent: root,
		AllowLiveWAL: true,
	})
	if err != nil {
		t.Fatalf("authorized NativeParent live WAL failed: %v", err)
	}
	snap, err := frozen.Open()
	if err != nil {
		t.Fatal(err)
	}
	count, sum, err := queryItemCountAndSum(snap)
	if closeErr := snap.Close(); err != nil || closeErr != nil || count != 1 || sum != 99 {
		t.Fatalf("authorized NativeParent live WAL query = (%d, %d, %v, %v)", count, sum, err, closeErr)
	}

	// 2. Unauthorized NativeParent still rejected with ErrUnsafeSnapshot.
	_, err = sqliteengine.FreezeReadOnlyContext(t.Context(), path, 16<<20, sqliteengine.FreezeOptions{
		NativeParent: filepath.Join(root, "other"),
		AllowLiveWAL: true,
	})
	if !errors.Is(err, sqliteengine.ErrUnsafeSnapshot) {
		t.Fatalf("unauthorized NativeParent got %v, want ErrUnsafeSnapshot", err)
	}

	// 3. Exceeding maxBytes on live WAL returns ErrSnapshotTooLarge.
	_, err = sqliteengine.FreezeReadOnlyContext(t.Context(), path, 1024, sqliteengine.FreezeOptions{
		NativeParent: root,
		AllowLiveWAL: true,
	})
	if !errors.Is(err, sqliteengine.ErrSnapshotTooLarge) {
		t.Fatalf("tiny maxBytes on live WAL got %v, want ErrSnapshotTooLarge", err)
	}

	// 4. Hard-linked -shm is rejected with ErrUnsafeSnapshot (never downgraded to busy).
	linkPath := filepath.Join(root, "shm-link-"+strconv.Itoa(os.Getpid()))
	if err := os.Link(path+"-shm", linkPath); err != nil {
		t.Fatal(err)
	}
	_, err = sqliteengine.FreezeReadOnlyContext(t.Context(), path, 16<<20, sqliteengine.FreezeOptions{
		AllowLiveWAL: true,
	})
	if !errors.Is(err, sqliteengine.ErrUnsafeSnapshot) {
		t.Fatalf("hard-linked -shm got %v, want ErrUnsafeSnapshot", err)
	}
}
