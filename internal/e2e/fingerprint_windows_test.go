//go:build windows

package e2e

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/testutil"
)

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
		fmt.Fprintf(digest, "%q|%v|%d|%d\n", rel, info.Mode(), info.Size(), info.ModTime().UnixNano())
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
