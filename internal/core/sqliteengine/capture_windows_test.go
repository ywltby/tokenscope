//go:build windows

package sqliteengine_test

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func legacyWALFixture(t *testing.T, root string) (main, wal []byte) {
	t.Helper()
	checkout := testutil.CheckoutRoot(t)
	path := filepath.Join(root, "writer", "cache.db")
	cmd := exec.Command("python", "-B", "-X", "utf8", filepath.Join(checkout, "scripts", "make_legacy_cache.py"), path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("legacy fixture: %v\n%s", err, output)
	}
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, query := range []string{
		"PRAGMA wal_autocheckpoint=0",
		"PRAGMA wal_checkpoint(TRUNCATE)",
		"INSERT INTO events (file_id, ts, record_id, model, session_id, project, input, output, cache_write, cache_read) SELECT file_id, ts, 'wal-only', model, session_id, project, 1000, 0, 0, 0 FROM events WHERE record_id='m1'",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	main, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wal, err = os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if len(wal) <= 32 {
		t.Fatalf("fixture has no uncheckpointed frames: WAL length %d", len(wal))
	}
	return main, wal
}

func captureFixtureFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

type captureFingerprint struct {
	name string
	size uint64
	mod  time.Time
	hash [32]byte
}

func captureFingerprintDir(t *testing.T, dir string) []captureFingerprint {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]captureFingerprint, 0, len(entries)+1)
	root, err := fsutil.InspectNoFollow(dir)
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, captureFingerprint{name: ".", size: root.Size, mod: root.Modified})
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := fsutil.InspectNoFollow(path)
		if err != nil || info.IsDir || info.Reparse {
			t.Fatalf("fingerprint %s: %v, %v", path, info, err)
		}
		bytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, captureFingerprint{entry.Name(), info.Size, info.Modified, sha256.Sum256(bytes)})
	}
	return out
}

func TestCaptureReadOnlyReplaysLegacyWALWithoutSourceWrites(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	main, wal := legacyWALFixture(t, root)
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(source, "cache.db")
	captureFixtureFile(t, path, main)
	captureFixtureFile(t, path+"-wal", wal)
	before := captureFingerprintDir(t, source)
	if len(before) != 3 {
		t.Fatalf("there must be no SHM: %+v", before)
	}
	control, err := sqliteengine.OpenSnapshotReadOnly(main)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := control.QueryString("SELECT count(*) FROM events"); err != nil || got != "3" {
		t.Fatalf("main-only control = %s, %v", got, err)
	}
	if err := control.Close(); err != nil {
		t.Fatal(err)
	}
	limit := int64(len(main) + len(wal))
	snapshot, err := sqliteengine.CaptureReadOnly(path, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	for _, file := range []string{path, path + "-wal"} {
		// An open writer proves the source guards were released before return.
		w, err := os.OpenFile(file, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("capture retained source handles for %s: %v", file, err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := snapshot.QueryString("SELECT sum(input) FROM events WHERE record_id='wal-only'"); err != nil || got != "1000" {
		t.Fatalf("committed WAL row = %s, %v", got, err)
	}
	if got, err := snapshot.QueryString("SELECT count(*) FROM events"); err != nil || got != "4" {
		t.Fatalf("captured event count = %s, %v", got, err)
	}
	if got, err := sqliteengine.CaptureReadOnly(path, limit-1); !errors.Is(err, sqliteengine.ErrSnapshotTooLarge) {
		if got != nil {
			got.Close()
		}
		t.Fatalf("sum cap not enforced: %v", err)
	}
	if after := captureFingerprintDir(t, source); !reflect.DeepEqual(before, after) {
		t.Fatalf("capture source changed\nbefore: %+v\nafter: %+v", before, after)
	}
}

func TestCaptureReadOnlyRejectsHotJournalAndSharesNoRetryPolicy(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	main, wal := legacyWALFixture(t, root)
	path := filepath.Join(root, "cache.db")
	captureFixtureFile(t, path, main)
	limit := int64(len(main) + len(wal))
	journal := path + "-journal"
	captureFixtureFile(t, journal, []byte("unrecovered journal"))
	for _, includeWAL := range []bool{false, true} {
		if includeWAL {
			captureFixtureFile(t, path+"-wal", wal)
		}
		snapshot, err := sqliteengine.CaptureReadOnly(path, limit)
		if snapshot != nil || !errors.Is(err, sqliteengine.ErrHotJournal) {
			t.Fatalf("capture with nonempty journal and WAL=%t: %v %v", includeWAL, snapshot, err)
		}
	}
	// A zero prefix is not proof that SQLite cleared the entire header.
	for _, size := range []int{13, 28} {
		captureFixtureFile(t, journal, append(make([]byte, size-1), 1))
		if got, err := sqliteengine.CaptureReadOnly(path, limit); got != nil || !errors.Is(err, sqliteengine.ErrHotJournal) {
			t.Fatalf("capture with a %d-byte partially cleared rollback header: %v %v", size, got, err)
		}
	}
	captureFixtureFile(t, journal, nil)
	waiting, err := os.OpenFile(path+"-wal", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer waiting.Close()
	if got, err := sqliteengine.CaptureReadOnly(path, limit); got != nil || !errors.Is(err, sqliteengine.ErrSharingViolation) {
		t.Fatalf("capture with active WAL writer: %v, %v", got, err)
	}
	mainHandle, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("sharing failure leaked a main handle: %v", err)
	}
	if err := mainHandle.Close(); err != nil {
		t.Fatal(err)
	}
	if err := waiting.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := sqliteengine.CaptureReadOnly(path, limit)
	if err != nil {
		t.Fatalf("caller retry after locks released: %v", err)
	}
	defer snapshot.Close()
	if _, err := sqliteengine.CaptureReadOnly(filepath.Join(root, "absent.db"), limit); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing source must retain ErrNotExist: %v", err)
	}
	empty := filepath.Join(root, "empty.db")
	captureFixtureFile(t, empty, nil)
	if snap, err := sqliteengine.CaptureReadOnly(empty, limit); snap != nil || !errors.Is(err, sqliteengine.ErrEmptySnapshot) {
		t.Fatalf("caller cannot distinguish empty source: %v, %v", snap, err)
	}
}

func TestCaptureReadOnlyRejectsHardlinksAndRedirectedPaths(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	main, wal := legacyWALFixture(t, root)
	limit := int64(len(main) + len(wal))
	peer := filepath.Join(root, "peer")
	if err := os.Mkdir(peer, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(peer, "cache.db")
	captureFixtureFile(t, target, main)
	captureFixtureFile(t, target+"-wal", wal)
	ancestor := filepath.Join(root, "redirect")
	if err := os.Symlink(peer, ancestor); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(root, "hardlink.db")
	if err := os.Link(target, linked); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(peer, "plain.db")
	captureFixtureFile(t, plain, main)
	alias := filepath.Join(root, "leaf-symlink.db")
	if err := os.Symlink(plain, alias); err != nil {
		t.Fatal(err)
	}
	sidecar := filepath.Join(root, "sidecar.db")
	captureFixtureFile(t, sidecar, main)
	if err := os.Link(target+"-wal", sidecar+"-wal"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(ancestor, "cache.db"), linked, sidecar, alias} {
		if got, err := sqliteengine.CaptureReadOnly(path, limit); got != nil || !errors.Is(err, sqliteengine.ErrUnsafeSnapshot) {
			t.Fatalf("captured unsafe path %q: %v, %v", path, got, err)
		}
	}
	busyPeer, err := os.OpenFile(target, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer busyPeer.Close()
	if snap, err := sqliteengine.CaptureReadOnly(linked, limit); snap != nil ||
		!errors.Is(err, sqliteengine.ErrUnsafeSnapshot) || errors.Is(err, sqliteengine.ErrSharingViolation) {
		t.Fatalf("an occupied hard link must not be retryable: %v, %v", snap, err)
	}
}

func TestFreezeCapturesExactRawDigestAndAllowsNestedRestrictedReads(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	main, wal := legacyWALFixture(t, root)
	conversations := filepath.Join(root, "conversations")
	if err := os.Mkdir(conversations, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(conversations, "sess.db")
	captureFixtureFile(t, path, main)
	captureFixtureFile(t, path+"-wal", wal)
	var stats sqliteengine.CaptureStats
	frozen, err := sqliteengine.FreezeReadOnly(path, int64(len(main)+len(wal)), sqliteengine.FreezeOptions{NativeParent: root, Stats: &stats})
	if err != nil {
		t.Fatal(err)
	}
	before := captureFingerprintDir(t, conversations)
	var framed []byte
	for _, part := range [][]byte{main, wal} {
		framed = binary.BigEndian.AppendUint64(framed, uint64(len(part)))
		framed = append(framed, part...)
	}
	expected := sha256.Sum256(framed)
	if got := frozen.Digest(); got != hex.EncodeToString(expected[:]) || frozen.Key() != strings.ToLower(path) {
		t.Fatalf("wrong pre-replay cache key or digest: %q %q", frozen.Key(), got)
	}
	if stats.Attempted != 1 || stats.Opened != 1 || stats.BytesRead != int64(len(main)+len(wal)) || stats.PeakBytes < stats.BytesRead {
		t.Fatalf("capture metrics: %+v", stats)
	}
	// Handles (including the conversations pin) are released before replay.
	writer, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	snap, err := frozen.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	err = snap.WithStatement("SELECT count(*) FROM events", func(a *sqlite3.Stmt) error {
		return snap.WithStatement("SELECT input FROM events WHERE record_id='wal-only'", func(b *sqlite3.Stmt) error {
			if !a.Step() || a.ColumnInt(0) != 4 || !b.Step() || b.ColumnInt(0) != 1000 {
				t.Error("nested restricted statements didn't see the same committed image")
			}
			return errors.Join(a.Err(), b.Err())
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := frozen.Open(); err == nil {
		t.Fatal("frozen image could be consumed twice")
	}
	if after := captureFingerprintDir(t, conversations); !reflect.DeepEqual(before, after) {
		t.Fatalf("source changed: before=%+v after=%+v", before, after)
	}
}

func TestNativeFreezeClassifiesBusyWithoutWorkspaceRetryAndChecksParent(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	if err := os.Mkdir(filepath.Join(root, "conversations"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "conversations", "busy.db")
	captureFixtureFile(t, path, []byte{1})
	holder, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	var stats sqliteengine.CaptureStats
	_, err = sqliteengine.FreezeReadOnly(path, 1<<20, sqliteengine.FreezeOptions{NativeParent: root, Stats: &stats})
	if err == nil || errors.Is(err, sqliteengine.ErrSharingViolation) || stats.Attempted != 1 || stats.Opened != 0 || stats.BytesRead != 0 {
		t.Fatalf("native busy must be one non-retryable attempt: %v %+v", err, stats)
	}
	stats = sqliteengine.CaptureStats{}
	_, err = sqliteengine.FreezeReadOnly(path, 1<<20, sqliteengine.FreezeOptions{NativeParent: filepath.Join(root, "unselected"), Stats: &stats})
	if !errors.Is(err, sqliteengine.ErrUnsafeSnapshot) || stats.Attempted != 0 {
		t.Fatalf("unselected parent visited: %v %+v", err, stats)
	}
}
