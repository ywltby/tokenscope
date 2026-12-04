//go:build windows

package golden

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestMaterializeGoldenJunctionWithStrictPreflightUnchanged(t *testing.T) {
	ws := testutil.RecycledTempDir(t)
	parent, target := goldenJunctionDirs(t, ws)
	link := filepath.Join(parent, "borrowed")
	writeJunctionManifest(t, ws, `[{"link":"agents/claude/borrowed","target":"agents/antigravity/brain/session"}]`)
	if _, err := acceptance.ValidateAcceptanceEnv(ws, "", acceptance.BeforeSpawn); err != nil {
		t.Fatalf("plain clone must pass existing strict preflight: %v", err)
	}
	changed, err := MaterializeFixtureJunctions(context.Background(), ws)
	if err != nil || !changed {
		t.Fatalf("declared contained fixture junction was not materialized: %v/%v", changed, err)
	}
	info, err := fsutil.InspectNoFollow(link)
	if err != nil || !info.IsDir || !info.Reparse {
		t.Fatalf("fixture must be an actual directory reparse: %+v / %v", info, err)
	}
	actual, err := os.Readlink(link)
	actual = strings.TrimPrefix(actual, `\\?\`)
	if err != nil || !strings.EqualFold(filepath.Clean(actual), target) {
		t.Fatalf("actual safe junction target %q, want %q / %v", actual, target, err)
	}
	if _, err = acceptance.ValidateAcceptanceEnv(ws, "", acceptance.BeforeSpawn); err == nil {
		t.Fatal("acceptance root after junction creation should still be rejected")
	}
	if changed, err = MaterializeFixtureJunctions(context.Background(), ws); err == nil || changed {
		t.Fatalf("a preexisting junction bypassed the initial plain-root proof: %v/%v", changed, err)
	}
}

func TestMaterializeGoldenJunctionRejectsAllUnsafeDeclarationsBeforeFirstWrite(t *testing.T) {
	const good = `{"link":"agents/claude/borrowed","target":"agents/antigravity/brain/session"}`
	for _, tc := range []struct{ name, json string }{
		{"parent escape", `[` + good + `,{"link":"agents/claude/out","target":"agents/../other"}]`},
		{"absolute", `[` + good + `,{"link":"agents/claude/out","target":"C:/elsewhere"}]`},
		{"duplicate key", `[{"link":"agents/claude/borrowed","link":"agents/claude/borrowed","target":"agents/antigravity/brain/session"}]`},
		{"duplicate folding", `[` + good + `,{"link":"agents/claude/BORROWED","target":"agents/antigravity/brain/session"}]`},
		{"ancestor loop", `[` + good + `,{"link":"agents/claude/loop","target":"agents/claude"}]`},
		{"target contains another junction", `[` + good + `,{"link":"agents/antigravity/brain/session/back","target":"agents/claude"}]`},
		{"additional field", `[{"link":"agents/claude/borrowed","target":"agents/antigravity/brain/session","ignored":true}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := testutil.RecycledTempDir(t)
			parent, _ := goldenJunctionDirs(t, ws)
			writeJunctionManifest(t, ws, tc.json)
			if changed, err := MaterializeFixtureJunctions(context.Background(), ws); err == nil || changed {
				t.Fatalf("accepted unsafe fixture declaration: %v/%v", changed, err)
			}
			if _, err := os.Lstat(filepath.Join(parent, "borrowed")); !os.IsNotExist(err) {
				t.Fatalf("a different valid entry was created before rejecting plan: %v", err)
			}
		})
	}
}

func TestMaterializeGoldenJunctionRejectsHardLinksBeforeChangingWorkspace(t *testing.T) {
	ws := testutil.RecycledTempDir(t)
	parent, target := goldenJunctionDirs(t, ws)
	plain := filepath.Join(target, "synthetic.jsonl")
	if err := os.WriteFile(plain, []byte("{\"synthetic\":true}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(plain, filepath.Join(target, "hard-linked.jsonl")); err != nil {
		t.Fatal(err)
	}
	writeJunctionManifest(t, ws, `[{"link":"agents/claude/borrowed","target":"agents/antigravity/brain/session"}]`)
	if changed, err := MaterializeFixtureJunctions(context.Background(), ws); err == nil || changed {
		t.Fatalf("accepted a workspace containing an ordinary file with multiple hard links: %v/%v", changed, err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "borrowed")); !os.IsNotExist(err) {
		t.Fatalf("junction materialized after hard-link preflight failure: %v", err)
	}
}

func goldenJunctionDirs(t *testing.T, root string) (string, string) {
	t.Helper()
	parent := filepath.Join(root, "agents", "claude")
	target := filepath.Join(root, "agents", "antigravity", "brain", "session")
	for _, p := range []string{parent, target} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return parent, target
}

func writeJunctionManifest(t *testing.T, root, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "junctions.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
