// Package testutil provides Windows Recycle Bin-backed Go test fixtures.
// It is for tests only. Production code must not import this package.
package testutil

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const repoModule = "module github.com/ywltby/tokenscope"

// GoFixtureParent keeps short Windows fixture paths beneath target, under a
// directory omitted by Go's wildcard package walk. This keeps package discovery
// independent of fixtures being created or recycled by concurrent test runs.
func GoFixtureParent(repo string) string { return filepath.Join(repo, "target", "_g") }

// RecycledTempDir returns a new ordinary directory under this checkout's
// target. Successful test fixtures go to the Windows Recycle Bin, with a
// receipt. Failed tests leave their fixture in place for diagnosis.
// Register handles opened inside the fixture for close before this cleanup
// (defer in the test or a subsequent t.Cleanup).
func RecycledTempDir(t testing.TB) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("disk fixture requires the Windows Recycle Bin; no permanent cleanup fallback")
	}

	repo := CheckoutRoot(t)
	target := filepath.Join(repo, "target")
	parent := GoFixtureParent(repo)
	for _, dir := range []string{target, parent} {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			t.Fatalf("create fixture parent: %v", err)
		}
		requirePlainDirectory(t, dir)
	}
	root, err := os.MkdirTemp(parent, "ts-go-")
	if err != nil {
		t.Fatalf("create fixture: %v", err)
	}
	if filepath.Dir(root) != parent || !filepath.IsAbs(root) {
		t.Fatalf("refusing invalid fixture root %q under %q", root, parent)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("retained failing fixture: %s", root)
			return
		}
		cmd := exec.Command("python", "-B", "-X", "utf8", "-c", recycleFixture, root, parent)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("recycle failed (no permanent cleanup fallback) for %s: %v\n%s", root, err, out)
			return
		}
		t.Log(strings.TrimSpace(string(out)))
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
			script := filepath.Join(dir, "scripts", "run_rust_tests.py")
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

const recycleFixture = `from collections import Counter
import os
from pathlib import Path
import stat
import sys

root, parent = (Path(value) for value in sys.argv[1:3])
reparse = stat.FILE_ATTRIBUTE_REPARSE_POINT
if (not root.is_absolute() or root.parent != parent
        or not root.name.startswith("ts-go-")
        or root.resolve(strict=True) != root
        or parent.resolve(strict=True) != parent
        or os.lstat(parent).st_file_attributes & reparse
        or os.lstat(root).st_file_attributes & reparse):
    raise OSError(f"Refusing unsafe fixture root: {root}")

# The legacy helper's length pass may follow directory junctions on Windows.
# Inspect the synthetic tree without following reparse points first. Known
# internal witnesses are safe to recycle together. Anything that could leave
# this single fixture or recurse via a junction is diagnosed and preserved.
ordinary = {root}
linked = []
hardlinks = []
stack = [root]
while stack:
    directory = stack.pop()
    with os.scandir(directory) as entries:
        for entry in entries:
            path = Path(entry.path)
            metadata = entry.stat(follow_symlinks=False)
            if metadata.st_file_attributes & reparse:
                if metadata.st_reparse_tag == 0x80000023: # AF_UNIX is not a name redirect.
                    continue
                if metadata.st_reparse_tag not in (0xA0000003, 0xA000000C): # junction or symlink
                    raise OSError(f"Unknown reparse tag under fixture: {path}")
                raw = os.readlink(path)
                if raw.startswith(("\\\\?\\", "\\??\\")):
                    raw = raw[4:]
                target = Path(os.path.abspath(path.parent / raw))
                linked.append((path, target))
                continue
            ordinary.add(path)
            if stat.S_ISDIR(metadata.st_mode):
                stack.append(path)
            else:
                # DirEntry.stat on Windows can omit file id and link count.
                full = os.stat(path, follow_symlinks=False)
                if full.st_nlink > 1:
                    hardlinks.append((path, (full.st_dev, full.st_ino), full.st_nlink))
for path, target in linked:
    if (target not in ordinary or target == root
            or any(other.is_relative_to(target) for other, _ in linked)):
        raise OSError(f"Refusing fixture link to an external, cyclic, or nested target: {path}")
inside_counts = Counter(identity for _, identity, _ in hardlinks)
for path, identity, count in hardlinks:
    if not identity[1] or inside_counts[identity] != count:
        raise OSError(f"Refusing fixture with hard-link peers outside this tree: {path}")

sys.path.insert(0, str(Path.cwd() / "scripts"))
from run_rust_tests import _cleanup
_cleanup(root, parent)
print("Verified Windows Recycle Bin entry:", root)
`
