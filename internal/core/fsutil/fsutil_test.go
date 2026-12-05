package fsutil_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestAtomicWriteCreatesAndReplacesInSameDirectory(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "设置")
	path := filepath.Join(dir, "settings.toml")
	for _, body := range [][]byte{[]byte("old"), []byte("新版配置")} {
		if err := fsutil.AtomicWrite(path, body); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("after write got %q, %v; want %q", got, err, body)
		}
	}
	assertDirectoryEntries(t, dir, "settings.toml")
}

func TestAtomicWriteCannotReplaceDirectoryOrLeaveStagingFile(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "occupied")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "witness"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fsutil.AtomicWrite(dir, []byte("replace")); err == nil {
		t.Fatal("replaced a nonempty directory with a file")
	}
	body, err := os.ReadFile(filepath.Join(dir, "witness"))
	if err != nil || string(body) != "keep" {
		t.Fatalf("old target lost on failure: %q, %v", body, err)
	}
	assertDirectoryEntries(t, root, "occupied")
}

func TestAtomicWritesDoNotCrossConcurrentTargets(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	const workers, rounds = 8, 8
	var group sync.WaitGroup
	for i := range workers {
		group.Go(func() {
			path := filepath.Join(root, fmt.Sprintf("target-%d", i))
			for round := range rounds {
				want := fmt.Sprintf("target %d round %d", i, round)
				if err := fsutil.AtomicWrite(path, []byte(want)); err != nil {
					t.Errorf("write %s: %v", path, err)
					return
				}
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Errorf("read %s = %q, %v; want %q", path, got, err, want)
					return
				}
			}
		})
	}
	group.Wait()
	items, err := os.ReadDir(root)
	if err != nil || len(items) != workers {
		t.Fatalf("unexpected extra/missing staging files: %v, %v", items, err)
	}
}

func assertDirectoryEntries(t *testing.T, root, only string) {
	t.Helper()
	items, err := os.ReadDir(root)
	if err != nil || len(items) != 1 || items[0].Name() != only {
		t.Fatalf("directory contents: %v, %v; want just %q", items, err, only)
	}
}
