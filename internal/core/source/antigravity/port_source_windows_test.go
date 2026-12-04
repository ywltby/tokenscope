//go:build windows

package antigravity

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortAntigravityLinkedConversationsCannotWidenScope(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	selected, external := filepath.Join(root, "selected"), filepath.Join(root, "external")
	brain := filepath.Join(selected, "brain")
	suffix := filepath.Join(".system_generated", "logs", "transcript.jsonl")
	inside := writeAdapterFixture(t, filepath.Join(brain, "inside", suffix), unknownPlannerFixture)
	outside := writeAdapterFixture(t, filepath.Join(external, "outside", suffix), unknownPlannerFixture)
	brokenTarget, parkedTarget := filepath.Join(root, "original"), filepath.Join(root, "parked-target")
	if err := os.Mkdir(brokenTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	makeLink := func(name, target string) string {
		t.Helper()
		link := filepath.Join(brain, name)
		cmd := exec.CommandContext(t.Context(), "pwsh", "-NoProfile", "-NonInteractive", "-Command",
			"New-Item -ItemType Junction -Path $env:TOKENSCOPE_TEST_JUNCTION -Target $env:TOKENSCOPE_TEST_JUNCTION_TARGET -ErrorAction Stop | Out-Null")
		cmd.Env = append(os.Environ(), "TOKENSCOPE_TEST_JUNCTION="+link, "TOKENSCOPE_TEST_JUNCTION_TARGET="+target)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("synthetic junction: %v\n%s", err, b)
		}
		// Unnest the junction objects after evidence capture, leaving the targets alone.
		// They can then be sent to the Recycle Bin together without circular traversal.
		t.Cleanup(func() {
			if err := os.Rename(link, filepath.Join(root, "parked-"+name)); err != nil {
				t.Errorf("cannot move synthetic witness within fixture: %v", err)
			}
		})
		return link
	}
	escaped := makeLink("escaped", filepath.Dir(filepath.Dir(filepath.Dir(outside))))
	makeLink("cycle", brain)
	makeLink("broken", brokenTarget)
	if err := os.Rename(brokenTarget, parkedTarget); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Rename(parkedTarget, brokenTarget); err != nil {
			t.Errorf("cannot restore synthetic broken target within fixture: %v", err)
		}
	})
	a := NewAdapter(selected, "", MissingWorkspace())
	got := a.Discover(nil)
	if !slices.Equal(got.Files, []string{inside}) || len(got.Diagnostics) != 3 {
		t.Fatalf("linked conversation selection: %+v", got)
	}
	for _, path := range []string{filepath.Join(escaped, suffix), outside} {
		p, err := a.ParseFile(path)
		if err == nil || p.Stats.IOErrors != 1 || len(p.Events) != 0 || p.ContentSHA256 != nil {
			t.Fatalf("escaped path reached parser: %+v %v", p, err)
		}
	}
}

func TestPortAntigravityWorkspaceURIProjectsOnlyKnownConversations(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	transcript := func(id string) string {
		return writeAdapterFixture(t, filepath.Join(root, "brain", id, ".system_generated", "logs", "transcript.jsonl"), unknownPlannerFixture)
	}
	mapped, unknown := transcript("mapped"), transcript("lost")
	db, err := sqliteengine.OpenReadWrite(filepath.Join(root, workspaceFile), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE conversation_summaries(conversation_id TEXT, workspace_uris TEXT);
INSERT INTO conversation_summaries VALUES ('mapped','["file:///c:/test/%E5%B7%A5%E4%BD%9C"]');`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	expected, ok := projectpath.Normalize(`C:\test\工作`)
	if !ok || expected != "C:/test/工作" {
		t.Fatalf("project normalizer did not preserve known Unicode identity: %q", expected)
	}
	a := NewAdapter(root, "", LoadWorkspace(root, ""))
	for _, entry := range []struct {
		path, want string
		known      bool
	}{{mapped, expected, true}, {unknown, model.UnknownProject, false}} {
		out, err := a.ParseFile(entry.path)
		if err != nil || len(out.Events) != 1 || out.Events[0].Project != entry.want {
			t.Fatalf("workspace project %s: %+v %v", entry.want, out, err)
		}
		e := out.Events[0]
		if entry.known && (e.EventCWD == nil || e.SessionInitialCWD == nil || *e.EventCWD != expected || *e.SessionInitialCWD != expected) ||
			!entry.known && (e.EventCWD != nil || e.SessionInitialCWD != nil) {
			t.Fatalf("workspace CWD proof incorrectly projected: %+v", e)
		}
	}
}
