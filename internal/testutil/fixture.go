// Package testutil provides Windows Recycle Bin-backed Go test fixtures.
// It is for tests only. Production code must not import this package.
package testutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const repoModule = "module github.com/ywltby/tokenscope"

// GoFixtureParent keeps short Windows fixture paths under a dot-prefixed
// root omitted by Go's wildcard package walk. This keeps package discovery
// independent of fixtures being created or recycled by concurrent test runs.
func GoFixtureParent(repo string) string { return filepath.Join(repo, ".tmp") }

// RecycledTempDir returns a new ordinary directory under this checkout's
// .tmp root. Successful test fixtures go to the Windows Recycle Bin, with a
// receipt. Failed tests leave their fixture in place for diagnosis.
// Register handles opened inside the fixture for close before this cleanup
// (defer in the test or a subsequent t.Cleanup).
func RecycledTempDir(t testing.TB) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("disk fixture requires the Windows Recycle Bin; no permanent cleanup fallback")
	}

	repo := CheckoutRoot(t)
	parent := GoFixtureParent(repo)
	if err := os.Mkdir(parent, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		t.Fatalf("create fixture parent: %v", err)
	}
	requirePlainDirectory(t, parent)
	root, err := os.MkdirTemp(parent, "ts-go-")
	if err != nil {
		t.Fatalf("create fixture: %v", err)
	}
	if filepath.Dir(root) != parent || !filepath.IsAbs(root) {
		t.Fatalf("refusing invalid fixture root %q under %q", root, parent)
	}
	if _, err := worker.request(repo, "track", root); err != nil {
		t.Fatalf("cannot track fixture %s: %v", root, err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("retained failing fixture: %s", root)
			return
		}
		started := time.Now()
		pid, err := worker.request(repo, "recycle", root)
		if err != nil {
			t.Errorf("recycle failed (no permanent cleanup fallback) for %s: %v", root, err)
			return
		}
		t.Logf("Verified Windows Recycle Bin entry: %s (worker=%d elapsed=%s)", root, pid, time.Since(started))
	})
	return root
}

// CheckoutRoot locates this checkout without depending on fixture depth.
func CheckoutRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for filepath.IsAbs(dir) {
		goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		first, _, _ := strings.Cut(string(goMod), "\n")
		if err == nil && strings.TrimSuffix(first, "\r") == repoModule {
			requirePlainDirectory(t, dir)
			script := filepath.Join(dir, "scripts", "windows_recycle_target.py")
			if info, err := os.Lstat(script); err != nil || !info.Mode().IsRegular() {
				t.Fatalf("missing repository recycle helper at %q: %v", script, err)
			}
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			break
		}
		dir = up
	}
	t.Fatal("cannot locate TokenScope checkout from Go test package")
	return ""
}

func requirePlainDirectory(t testing.TB, path string) {
	t.Helper()
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		t.Fatalf("fixture location is not a clean absolute path: %q", path)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected a plain fixture directory at %q: %v", path, err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !strings.EqualFold(resolved, path) {
		t.Fatalf("refusing redirected fixture location %q: %q (%v)", path, resolved, err)
	}
}
