//go:build windows

package ccsimport

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestCCSStaticWALImportsLatestWithoutCreatingSHM(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	writerRoot := filepath.Join(root, "writer")
	sourceRoot := filepath.Join(root, "source")
	for _, path := range []string{writerRoot, sourceRoot} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := filepath.Join(writerRoot, "synthetic-ccs.db")
	writer := readerFixture(t, dbPath)
	readerExec(t, writer,
		"PRAGMA wal_autocheckpoint=0",
		"PRAGMA user_version=23",
		"PRAGMA wal_checkpoint(TRUNCATE)",
		"INSERT INTO proxy_request_logs VALUES('wal-only','claude','m',6,2,0,0,1770000000,'proxy',2)",
		"INSERT INTO usage_daily_rollups VALUES('2026-12-01','claude','v','m',1,6,2,0,0,2)",
		"PRAGMA user_version=24",
	)
	path := filepath.Join(sourceRoot, filepath.Base(dbPath))
	var capBytes int64
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(dbPath + suffix)
		if err != nil || (suffix == "-wal" && len(data) <= 32) {
			t.Fatalf("fixture %s: %d %v", suffix, len(data), err)
		}
		if err := os.WriteFile(path+suffix, data, 0600); err != nil {
			t.Fatal(err)
		}
		capBytes += int64(len(data))
	}
	readerClose(t, writer)
	before := readerFileState(t, sourceRoot)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	main, err := sqliteengine.OpenSnapshotReadOnly(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := main.QueryString("SELECT count(*) FROM proxy_request_logs")
	if closeErr := main.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || got != "0" {
		t.Fatalf("read of main without WAL = %q %v", got, err)
	}
	ctx := context.Background()
	if r, err := OpenReader(ctx, path, "", capBytes-1, time.Time{}); r != nil || !errors.Is(err, sqliteengine.ErrSnapshotTooLarge) {
		t.Fatalf("one-byte-below cap: %v %v", r, err)
	}
	r, err := OpenReader(ctx, path, root, capBytes, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	schema, err := r.Schema(ctx)
	if err != nil || schema.UserVersion != 24 {
		t.Fatalf("WAL schema version = %+v %v", schema, err)
	}
	requests, err := r.ReadRequests(ctx, 1)
	if err != nil || len(requests) != 1 || requests[0].RequestID == nil || *requests[0].RequestID != "wal-only" {
		t.Fatalf("WAL request = %+v %v", requests, err)
	}
	rollups, err := r.ReadRollups(ctx, 1)
	if err != nil || len(rollups) != 1 || rollups[0].InputTokens != 6 {
		t.Fatalf("WAL rollup = %+v %v", rollups, err)
	}
	if _, err := os.Lstat(path + "-shm"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("-shm created during frozen read: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if after := readerFileState(t, sourceRoot); !reflect.DeepEqual(before, after) {
		t.Fatalf("source changed, before=%+v after=%+v", before, after)
	}
	if len(before) != 2 {
		t.Fatalf("expected only main + WAL, got %+v", before)
	}
}

func TestCCSRealLiveWALWriterReadsCommittedRowsWithoutBlockingWriter(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "synthetic-ccs.db")
	writer := readerFixture(t, path)
	defer readerClose(t, writer)
	readerExec(t, writer, "INSERT INTO proxy_request_logs VALUES('committed','claude','m',6,2,0,0,1770000000,'proxy',2)")
	ctx := context.Background()
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO proxy_request_logs VALUES('pending','claude','m',8,2,0,0,1770000001,'proxy',2)"); err != nil {
		t.Fatal(err)
	}
	before := readerFileState(t, root)
	r, err := OpenReader(ctx, path, "", 64<<20, time.Time{})
	if err != nil {
		t.Fatalf("live WAL writer should be readable without blocking: %v", err)
	}
	rows, err := r.ReadRequests(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].RequestID == nil || *rows[0].RequestID != "committed" {
		_ = r.Close()
		t.Fatalf("live WAL rows = %+v %v, want only committed row", rows, err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if after := readerFileState(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("live WAL source changed, before=%+v after=%+v", before, after)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("writer commit blocked after OpenReader: %v", err)
	}
	r2, err := OpenReader(ctx, path, "", 64<<20, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	rows, err = r2.ReadRequests(ctx, 2)
	if err != nil || len(rows) != 2 {
		t.Fatalf("after commit rows = %+v %v, want 2", rows, err)
	}
}

func TestCCSBareWriteHandleFailsWithoutSourceMutationAndManualRetryWorks(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "synthetic-ccs.db")
	writer := readerFixture(t, path)
	readerExec(t, writer, "INSERT INTO proxy_request_logs VALUES('committed','claude','m',6,2,0,0,1770000000,'proxy',2)")
	readerClose(t, writer)

	bare, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	before := readerFileState(t, root)
	r, err := OpenReader(ctx, path, "", 64<<20, time.Time{})
	if r != nil || !errors.Is(err, ErrSourceBusy) || !errors.Is(err, sqliteengine.ErrSharingViolation) || !strings.Contains(err.Error(), "关闭 CC Switch") || !strings.Contains(err.Error(), "手动重试") {
		_ = bare.Close()
		t.Fatalf("bare write handle should fail with actionable manual retry: %v %v", r, err)
	}
	if after := readerFileState(t, root); !reflect.DeepEqual(before, after) {
		_ = bare.Close()
		t.Fatalf("busy source changed, before=%+v after=%+v", before, after)
	}
	if err := bare.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = OpenReader(ctx, path, "", 64<<20, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	rows, err := r.ReadRequests(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].RequestID == nil || *rows[0].RequestID != "committed" {
		t.Fatalf("manual retry = %+v %v", rows, err)
	}
}

type readerDiskFingerprint struct {
	name  string
	size  int64
	mtime time.Time
	hash  [32]byte
}

func readerFileState(t *testing.T, directory string) []readerDiskFingerprint {
	t.Helper()
	files, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var out []readerDiskFingerprint
	for _, file := range files {
		info, err := file.Info()
		if err != nil {
			t.Fatal(err)
		}
		f := readerDiskFingerprint{name: file.Name(), size: info.Size(), mtime: info.ModTime()}
		if !strings.HasSuffix(f.name, "-shm") {
			b, err := os.ReadFile(filepath.Join(directory, f.name))
			if err != nil {
				t.Fatal(err)
			}
			f.hash = sha256.Sum256(b)
		}
		out = append(out, f)
	}
	return out
}
