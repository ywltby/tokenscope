//go:build windows

package discovery_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortSourceDiscoveryDuplicateLinkCreationPreservesOriginalError(t *testing.T) {
	var root, link string
	var createdErr error
	var saved string
	// The fixture registers its Recycle Bin cleanup after this callback. It
	// runs first, allowing the saved creation error to be checked afterward.
	t.Cleanup(func() {
		if createdErr == nil || t.Failed() {
			return
		}
		if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("sealed temporary tree was not recycled: %v", err)
		}
		if !errors.Is(createdErr, fs.ErrExist) || createdErr.Error() != saved {
			t.Errorf("cleanup displaced original Win32 create-link error: %v", createdErr)
		}
	})
	root = testutil.RecycledTempDir(t)
	link = filepath.Join(root, "alias")
	target := filepath.Join(root, "ordinary-target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("real Windows symlink setup required; no privilege exemption: %v", err)
	}
	createdErr = os.Symlink(target, link)
	if !errors.Is(createdErr, fs.ErrExist) {
		t.Fatalf("same-path second creation must fail with original already-exists disposition: %v", createdErr)
	}
	var code syscall.Errno
	if !errors.As(createdErr, &code) || code == 0 {
		t.Fatalf("second creation error did not preserve native errno: %v", createdErr)
	}
	saved = createdErr.Error()
	t.Logf("verified second-create native Windows error %d preserved until recycle", code)
}

func TestPortSourceDiscoveryRealLinkAndDotDotIsolation(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	scope, outside := filepath.Join(root, "scope"), filepath.Join(root, "outside")
	home := filepath.Join(root, "home")
	safe := filepath.Join(scope, "sources", "claude", "projects")
	o := filepath.Join(outside, "sessions")
	gone := filepath.Join(scope, "gone-target")
	for _, p := range []string{safe, o, gone} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	broken, escape := filepath.Join(scope, "broken"), filepath.Join(scope, "escape")
	for _, pair := range [][2]string{{gone, broken}, {outside, escape}} {
		if err := os.Symlink(pair[0], pair[1]); err != nil {
			t.Fatalf("real Windows symlink setup required; no privilege exemption: %v", err)
		}
	}
	parked := filepath.Join(root, "parked")
	if err := os.Rename(gone, parked); err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Recreate the provable in-tree relation so proper recycle cleanup
		// never needs to follow a dangling or external fixture link.
		if err := os.Rename(parked, gone); err != nil {
			t.Error(err)
		}
	}()
	sentinel := filepath.Join(o, "sentinel.jsonl")
	const body = "synthetic outside acceptance input\n"
	if err := os.WriteFile(sentinel, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(sentinel)
	if err != nil {
		t.Fatal(err)
	}
	sep := string(os.PathSeparator)
	dotdot := scope + sep + "sources" + sep + "claude" + sep + "projects" + sep + ".." + sep + ".." + sep + ".." + sep + ".." + sep + "outside" + sep + "sessions"
	allowed := discovery.ContextForAcceptance(scope, discovery.StartupEnv{})
	allowed.Probe = func(path string) discovery.RootProbe {
		if !strings.HasPrefix(strings.ToLower(path), strings.ToLower(scope)+sep) {
			t.Fatalf("scope attempted real probe outside: %q", path)
		}
		if path == broken || path == escape || path == dotdot {
			t.Fatalf("scope attempted probing an unproven path %q", path)
		}
		return discovery.FilesystemProbe(path)
	}
	explicit := settings.Default()
	explicit.Sources.Claude = &settings.SourceConfig{Enabled: true, LegacyFormat: true, Dir: &dotdot}
	manual := settings.Default()
	manual.Sources.Claude = manualPaths(broken, escape)
	manual.Sources.Claude.AutoDiscover = true
	for _, cfg := range []settings.Settings{explicit, manual} {
		got := discovery.Resolve(allowed, cfg)
		legal := discoveryRoot(t, got, model.ClaudeCode, safe)
		if !legal.SelectedForCollection() || len(discoveryPaths(got, model.ClaudeCode)) != 1 || !strings.Contains(strings.Join(legal.Diagnostics, "\n"), "验收隔离") {
			t.Fatalf("one or more unproven source paths bypassed guard or lacked warning: %+v", got)
		}
	}
	inside := settings.Default()
	inside.Sources.Claude = &settings.SourceConfig{Enabled: true, LegacyFormat: true, Dir: &safe}
	if got := discoveryRoot(t, discovery.Resolve(allowed, inside), model.ClaudeCode, safe); !got.SelectedForCollection() {
		t.Fatalf("safe legacy root was over-rejected: %+v", got)
	}
	plain := discovery.ContextForHome(home, discovery.StartupEnv{})
	if r := discoveryRoot(t, discovery.Resolve(plain, explicit), model.ClaudeCode, dotdot); !r.SelectedForCollection() {
		t.Fatalf("ordinary mode lost legacy literal path: %+v", r)
	}
	if r := discoveryRoot(t, discovery.Resolve(plain, manual), model.ClaudeCode, escape); !r.SelectedForCollection() || !r.IdentityConfirmed {
		t.Fatalf("ordinary mode declined valid external link: %+v", r)
	}
	after, err := os.Stat(sentinel)
	actual, readErr := os.ReadFile(sentinel)
	if err != nil || readErr != nil || string(actual) != body || !after.ModTime().Equal(info.ModTime()) || after.Size() != info.Size() {
		t.Fatalf("outside synthetic sentinel changed: stat=%v contents=%q errors=%v,%v", after, actual, err, readErr)
	}
}
