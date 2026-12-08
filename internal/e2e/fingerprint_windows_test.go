//go:build windows

package e2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestFingerprintIgnoresUndefinedWindowsDirectorySize(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "profile")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	paths := []string{".", "profile"}
	contents := make(map[string][]byte)
	for i := range 32 {
		rel := fmt.Sprintf("profile/%02d.txt", i)
		data := []byte(fmt.Sprintf("synthetic witness %02d\n", i))
		if err := os.WriteFile(filepath.Join(root, rel), data, 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, rel)
		contents[rel] = data
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The local NTFS regression exposed 4096 here, but another filesystem may
	// legitimately return 0. Neither value is a directory content invariant.
	t.Logf("Windows reports synthetic directory size %d", info.Size())
	entries := make(map[string]fingerprintEntry)
	got, err := scanFingerprint(context.Background(), root, entries)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.New()
	for _, rel := range paths {
		info, err := os.Lstat(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		entry, ok := entries[rel]
		if !ok {
			t.Fatalf("fingerprint omitted %q", rel)
		}
		wantSize := int64(len(contents[rel]))
		if entry.size != wantSize {
			t.Errorf("%q fingerprint size = %d, want %d (Windows reports %d)", rel, entry.size, wantSize, info.Size())
		}
		fmt.Fprintf(digest, "%q|%v|%d|%d\n", rel, info.Mode(), wantSize, info.ModTime().UnixNano())
		if info.Mode().IsRegular() {
			content := sha256.Sum256(contents[rel])
			_, _ = digest.Write(content[:])
		}
	}
	if want := fmt.Sprintf("%x", digest.Sum(nil)); got != want {
		t.Errorf("fingerprint included undefined directory size: got %s want %s", got, want)
	}
}

func TestFingerprintReadsCurrentWindowsDirectoryMetadata(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "profile")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	old := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	// NTFS can still enumerate the parent entry with the old write time
	// immediately after creating a child, even though the directory's own
	// metadata already reflects the write.
	data := []byte("synthetic preflight witness\n")
	path := filepath.Join(dir, "witness")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := Fingerprint(root)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.New()
	for _, rel := range []string{".", "profile", "profile/witness"} {
		full := filepath.Join(root, rel)
		info, err := os.Lstat(full)
		if err != nil {
			t.Fatal(err)
		}
		if rel == "profile" && info.ModTime().Equal(old) {
			t.Fatal("synthetic write did not update the authoritative directory timestamp")
		}
		size := info.Size()
		if info.IsDir() {
			size = 0
		}
		fmt.Fprintf(digest, "%q|%v|%d|%d\n", rel, info.Mode(), size, info.ModTime().UnixNano())
		if info.Mode().IsRegular() {
			content := sha256.Sum256(data)
			_, _ = digest.Write(content[:])
		}
	}
	want := fmt.Sprintf("%x", digest.Sum(nil))
	if got != want {
		t.Errorf("freshly written directory was fingerprinted with stale enumeration metadata: got %s want %s", got, want)
	}
}

func TestFingerprintStillDetectsRealChanges(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	folder := filepath.Join(root, "profile")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(folder, "witness")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("before")
	fingerprint := func() string {
		t.Helper()
		got, err := Fingerprint(root)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := fingerprint()
	if again := fingerprint(); before != again {
		t.Fatalf("read-only snapshot changed the digest: %s != %s", before, again)
	}
	write("after!")
	if after := fingerprint(); before == after {
		t.Fatal("same-size file write escaped the fingerprint")
	}
}

func TestFingerprintStillDetectsWindowsMetadataChanges(t *testing.T) {
	for _, kind := range []string{"directory_mtime", "directory_mode", "file_size"} {
		t.Run(kind, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			dir := filepath.Join(root, "profile")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "witness")
			if err := os.WriteFile(file, []byte("before"), 0600); err != nil {
				t.Fatal(err)
			}
			old := time.Unix(1_700_000_000, 0)
			if err := os.Chtimes(dir, old, old); err != nil {
				t.Fatal(err)
			}
			g, err := newRealDataGuard(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "directory_mtime":
				err = os.Chtimes(dir, old, old.Add(time.Hour))
			case "directory_mode":
				err = os.Chmod(dir, 0500)
			case "file_size":
				err = os.WriteFile(file, []byte("different length"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			after, diff, err := g.check(t.Context(), "synthetic:"+kind)
			if err == nil || diff == nil || !g.incomplete || after == g.before {
				t.Fatalf("%s escaped protection: diff=%+v, error=%v", kind, diff, err)
			}
		})
	}
}
