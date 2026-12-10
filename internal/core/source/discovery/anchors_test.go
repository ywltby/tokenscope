package discovery

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestStartupEnvironmentIsCapturedOnceAndDistinguishesExplicitEmpty(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.Name(), "empty-test-value"))
	snapshot := CaptureStartupEnv()
	if !snapshot.CodexHomeSet || snapshot.CodexHome != "" || !snapshot.ClaudeConfigDirSet || snapshot.ClaudeConfigDir == "" {
		t.Fatalf("expected presence and contents to be preserved: %+v", snapshot)
	}
	absent, exists := os.LookupEnv("CODEX_HOME")
	if !exists || absent != "" {
		t.Fatalf("fixture did not establish explicit empty: %q, %t", absent, exists)
	}
	if err := os.Unsetenv("CODEX_HOME"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "changed-after-capture")
	fresh := CaptureStartupEnv()
	if fresh.CodexHomeSet || fresh.ClaudeConfigDir == snapshot.ClaudeConfigDir || !snapshot.CodexHomeSet {
		t.Fatalf("captured environment drifted: captured %+v / fresh %+v", snapshot, fresh)
	}
}

func TestProductionRootAnchorsAreFixedWithoutEnumeratingHome(t *testing.T) {
	home, err := filepath.Abs(filepath.Join("synthetic", t.Name()))
	if err != nil {
		t.Fatal(err)
	}
	ctx := ContextForHome(home, StartupEnv{})
	ctx.Probe = func(path string) RootProbe { return RootProbe{State: Ready, Canonical: path} }
	result := Resolve(ctx, settings.Default())
	expect := map[model.AgentKind][]string{
		model.ClaudeCode:     {filepath.Join(home, ".claude", "projects")},
		model.Codex:          {filepath.Join(home, ".codex", "archived_sessions"), filepath.Join(home, ".codex", "sessions")},
		model.WorkBuddy:      {filepath.Join(home, ".workbuddy", "projects")},
		model.WorkBuddyAI:    {filepath.Join(home, ".workbuddy-ai", "projects")},
		model.AntigravityCLI: {filepath.Join(home, ".gemini", "antigravity-cli")},
		model.CodeBuddyCLI:   {filepath.Join(home, ".codebuddy", "projects")},
	}
	if len(result.Roots) != 7 {
		t.Fatalf("fixed candidate count: %d", len(result.Roots))
	}
	for _, root := range result.Roots {
		paths := expect[root.App]
		if len(paths) == 0 || paths[0] != root.DisplayPath {
			t.Fatalf("unexpected default %s %q", root.App, root.DisplayPath)
		}
		expect[root.App] = paths[1:]
		if root.App == model.ClaudeCode && root.MappingPath != filepath.Join(home, ".claude.json") {
			t.Fatalf("incorrect Claude mapping: %q", root.MappingPath)
		}
	}
}

func TestFilesystemProbeRecognizesRealJunctionAliasAcrossSourceRoots(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	original := filepath.Join(root, "ordinary")
	alias := filepath.Join(root, "alias")
	if err := os.Mkdir(original, 0700); err != nil {
		t.Fatal(err)
	}
	makeLedgerDirectoryAlias(t, alias, original)
	ctx := Context{DefaultRoots: map[model.AgentKind][]string{
		model.ClaudeCode: {alias},
		model.WorkBuddy:  {original},
	}}
	resolved := Resolve(ctx, settings.Default())
	if len(resolved.Roots) != 2 {
		t.Fatalf("not exactly two root candidates: %+v", resolved.Roots)
	}
	for _, row := range resolved.Roots {
		if row.State != Ready || !row.IdentityConfirmed || row.IdentityKey != original || row.ConflictWith == "" || row.SelectedForCollection() {
			t.Fatalf("real junction alias did not produce an equal-root, two-sided refusal: %+v", row)
		}
	}
}
