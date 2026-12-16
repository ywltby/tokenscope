//go:build windows

package sqliteengine_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestProtectedSnapshotHoldsAndReleasesSourceGuard(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	path := filepath.Join(dir, "source.sqlite")
	db, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.Exec("CREATE TABLE witness(v); INSERT INTO witness VALUES ('original')"), db.Close()); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop protected query")
	err = sqliteengine.WithProtectedSnapshot(t.Context(), path, sqliteengine.FreezeOptions{ExactPath: true}, func(s *sqliteengine.Snapshot, info sqliteengine.ProtectedSnapshotInfo) error {
		if got, err := s.QueryString("SELECT v FROM witness"); err != nil || got != "original" {
			t.Fatalf("protected query=%q err=%v", got, err)
		}
		if info.SizeBytes == 0 {
			t.Fatal("missing source size")
		}
		if writer, err := os.OpenFile(path, os.O_RDWR, 0); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			if writer != nil {
				writer.Close()
			}
			t.Fatalf("source not locked during read: %v", err)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("missing callback failure: %v", err)
	}
	writer, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("source guard leaked: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("reader created a sidecar: entries=%v err=%v", entries, err)
	}
}

func TestProtectedSnapshotPinsInactiveJournalThroughVisit(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "source.sqlite")
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(conn.Exec("CREATE TABLE witness(v); INSERT INTO witness VALUES ('original');"), conn.Close()); err != nil {
		t.Fatal(err)
	}
	journal := path + "-journal"
	header := make([]byte, 28)
	header[12] = 1 // A cold journal can already contain header metadata.
	if err := os.WriteFile(journal, header, 0600); err != nil {
		t.Fatal(err)
	}
	opts := sqliteengine.FreezeOptions{ExactPath: true}
	if err := sqliteengine.WithProtectedSnapshot(t.Context(), path, opts, func(s *sqliteengine.Snapshot, _ sqliteengine.ProtectedSnapshotInfo) error {
		if got, err := s.QueryString("SELECT v FROM witness"); err != nil || got != "original" {
			t.Fatalf("protected query=%q err=%v", got, err)
		}
		if writer, err := os.OpenFile(journal, os.O_RDWR, 0); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			if writer != nil {
				writer.Close()
			}
			t.Fatalf("inactive journal was not guarded during visit: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if writer, err := os.OpenFile(journal, os.O_RDWR, 0); err != nil {
		t.Fatalf("inactive journal leaked a read handle: %v", err)
	} else if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(journal, filepath.Join(root, "alias-journal")); err != nil {
		t.Fatal(err)
	}
	if err := sqliteengine.WithProtectedSnapshot(t.Context(), path, opts, func(*sqliteengine.Snapshot, sqliteengine.ProtectedSnapshotInfo) error {
		t.Fatal("linked journal reached the SQLite page view")
		return nil
	}); !errors.Is(err, sqliteengine.ErrUnsafeSnapshot) {
		t.Fatalf("linked cold journal was not rejected by the handle guard: %v", err)
	}
}
