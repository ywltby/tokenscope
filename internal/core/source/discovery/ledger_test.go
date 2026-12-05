package discovery

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestDirVisitLedgerSeparatesRootsAndClaims(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "Synthetic", "Sessions")
	lower := strings.ToLower(root)
	var legacy DirVisitLedger
	if fresh, _ := legacy.EnterRoot(root, model.ClaudeCode); !fresh {
		t.Fatal("first legacy root blocked")
	}
	if fresh, prior := legacy.EnterRoot(lower, model.WorkBuddy); fresh || prior != model.ClaudeCode {
		t.Fatalf("legacy cross-app root = (%v,%v), want saved first owner", fresh, prior)
	}
	if fresh, _ := legacy.EnterClaimDir(lower, model.WorkBuddy); !fresh {
		t.Fatal("legacy cross-app claim was swallowed by the root owner")
	}
	if fresh, prior := legacy.EnterClaimDir(root, model.WorkBuddy); fresh || prior != model.WorkBuddy {
		t.Fatalf("legacy per-app revisit = (%v,%v)", fresh, prior)
	}

	modern := NewDirVisitLedger(true)
	if fresh, _ := modern.EnterClaimDir(root, model.ClaudeCode); !fresh {
		t.Fatal("first recursive claim blocked")
	}
	if fresh, _ := modern.EnterRoot(lower, model.WorkBuddy); !fresh {
		t.Fatal("first app's recursive claim shadowed another app's resolved root")
	}
	if fresh, prior := modern.EnterRoot(lower, model.ClaudeCode); fresh || prior != model.ClaudeCode {
		t.Fatalf("same-app ancestor/alias cycle = (%v,%v)", fresh, prior)
	}
}

func TestDirVisitLedgerJSONLExtensionUsesASCIICaseOnly(t *testing.T) {
	for path, want := range map[string]bool{"events.JSONL": true, "events.jſonl": false, ".jsonl": false, ".foo.jsonl": true} {
		if got := isWalkJSONL(path); got != want {
			t.Errorf("extension check for %q = %v, want %v", path, got, want)
		}
	}
}

func TestDirVisitLedgerJunctionsOrdinaryAndAcceptance(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	allowed, outside := filepath.Join(root, "allowed"), filepath.Join(root, "outside")
	claude, peer := filepath.Join(allowed, "claude"), filepath.Join(allowed, "peer")
	for _, path := range []string{claude, peer, outside} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	own := filepath.Join(claude, "mine.JSONL")
	shared := filepath.Join(peer, "shared.jsonl")
	external := filepath.Join(outside, "outside.jsonl")
	for _, path := range []string{own, shared, external, filepath.Join(claude, ".jsonl"), filepath.Join(peer, "ignored.txt")} {
		if err := os.WriteFile(path, []byte("synthetic fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	insideLink, aliasLink := filepath.Join(claude, "to-peer"), filepath.Join(claude, "to-peer-alias")
	outLink := filepath.Join(claude, "to-outside")
	for _, link := range [][2]string{{insideLink, peer}, {aliasLink, peer}, {outLink, outside}} {
		makeLedgerDirectoryAlias(t, link[0], link[1])
	}
	ordinary := NewDirVisitLedger(true)
	requireWalkFiles(t, WalkJSONLGuarded(claude, model.ClaudeCode, ordinary, ""), own, shared, external)
	requireWalkFiles(t, WalkJSONLGuarded(peer, model.WorkBuddy, ordinary, ""), shared)
	requireWalkFiles(t, WalkJSONLGuarded(insideLink, model.ClaudeCode, ordinary, ""))

	scope, err := newAcceptanceScope(allowed)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := scope.resolve(filepath.Join(insideLink, "shared.jsonl")); err != nil || got != shared {
		t.Fatalf("safe nested target got %q, err %v", got, err)
	}
	if _, err := scope.resolve(filepath.Join(outLink, "outside.jsonl")); !errors.Is(err, errAcceptanceEscape) {
		t.Fatalf("outside existing target not rejected as escape before probing: %v", err)
	}
	// Keep raw parents until link resolution has produced the actual route.
	sep := string(filepath.Separator)
	inScopeParent := insideLink + sep + ".." + sep + "peer"
	if got, err := scope.resolve(inScopeParent); err != nil || got != peer {
		t.Fatalf("safe parent after a junction got %q, err %v", got, err)
	}
	escapingParent := allowed + sep + ".." + sep + "outside"
	if _, err := scope.resolve(escapingParent); !errors.Is(err, errAcceptanceEscape) {
		t.Fatalf("escaping raw parent traversal was not rejected: %v", err)
	}
	if _, err := scope.resolve(filepath.Join(allowed, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing destination must fail closed: %v", err)
	}
	refusedRoot := walkJSONL(outLink, model.ClaudeCode, NewDirVisitLedger(true), scope, func(dir string) ([]os.DirEntry, error) {
		t.Fatalf("escaping root reached enumeration: %s", dir)
		return nil, nil
	})
	requireWalkFiles(t, refusedRoot)
	if len(refusedRoot.Diagnostics) != 1 {
		t.Fatalf("escaping root diagnostic: %v", refusedRoot.Diagnostics)
	}
	var enumerated []string
	guarded := walkJSONL(claude, model.ClaudeCode, NewDirVisitLedger(true), scope, func(dir string) ([]os.DirEntry, error) {
		enumerated = append(enumerated, dir)
		if !strings.EqualFold(dir, claude) && !strings.EqualFold(dir, peer) {
			t.Fatalf("acceptance walk attempted to enumerate unexpected target %q", dir)
		}
		return scope.readDir(dir)
	})
	requireWalkFiles(t, guarded, own, shared)
	if !reflect.DeepEqual(enumerated, []string{claude, peer}) {
		t.Fatalf("enumerated %v, want exactly the root and one canonical peer", enumerated)
	}
	if len(guarded.Diagnostics) != 1 || !strings.Contains(guarded.Diagnostics[0], outLink) {
		t.Fatalf("outside link was not individually diagnosed: %v", guarded.Diagnostics)
	}
	requireWalkFiles(t, WalkJSONLGuarded(claude, model.ClaudeCode, NewDirVisitLedger(true), allowed), own, shared)
}

func TestDirVisitLedgerScopeRejectsHardLinkBeforePublishingCandidate(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	allowed := filepath.Join(root, "allowed")
	if err := os.Mkdir(allowed, 0700); err != nil {
		t.Fatal(err)
	}
	peer, alias := filepath.Join(root, "outside.jsonl"), filepath.Join(allowed, "alias.jsonl")
	if err := os.WriteFile(peer, []byte("synthetic outside fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(peer, alias); err != nil {
		t.Fatal(err)
	}
	guarded := WalkJSONLGuarded(allowed, model.ClaudeCode, NewDirVisitLedger(true), allowed)
	requireWalkFiles(t, guarded)
	if len(guarded.Diagnostics) != 1 || !strings.Contains(guarded.Diagnostics[0], "hard-linked") {
		t.Fatalf("untrusted hard-link diagnostic: %v", guarded.Diagnostics)
	}
}

func requireWalkFiles(t *testing.T, got WalkResult, paths ...string) {
	t.Helper()
	slices.Sort(got.Files)
	slices.Sort(paths)
	if !slices.Equal(got.Files, paths) {
		t.Fatalf("files = %q, want %q; diagnostics: %v", got.Files, paths, got.Diagnostics)
	}
}

func makeLedgerDirectoryAlias(t *testing.T, path, target string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Fatal("Windows junction fixture should only run with RecycledTempDir")
	}
	cmd := exec.Command("pwsh", "-NoProfile", "-NonInteractive", "-Command",
		"New-Item -ItemType Junction -Path $env:TOKENSCOPE_TEST_JUNCTION -Target $env:TOKENSCOPE_TEST_JUNCTION_TARGET -ErrorAction Stop | Out-Null")
	cmd.Env = append(os.Environ(), "TOKENSCOPE_TEST_JUNCTION="+path, "TOKENSCOPE_TEST_JUNCTION_TARGET="+target)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create Windows fixture junction: %v\n%s", err, output)
	}
}
