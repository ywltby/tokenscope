package discovery

import (
	"os"
	"path/filepath"
	"strings"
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
		model.ClaudeCode:                    {filepath.Join(home, ".claude", "projects")},
		model.Codex:                         {filepath.Join(home, ".codex", "archived_sessions"), filepath.Join(home, ".codex", "sessions")},
		model.WorkBuddy:                     {filepath.Join(home, ".workbuddy", "projects")},
		model.WorkBuddyAI:                   {filepath.Join(home, ".workbuddy-ai", "projects")},
		model.AntigravityCLI:                {filepath.Join(home, ".gemini", "antigravity-cli")},
		model.CodeBuddyCLI:                  {filepath.Join(home, ".codebuddy", "projects")},
		model.AgentKind("deepseek-harness"): {filepath.Join(home, ".dsh", "sessions")},
		model.ZCode:                         {filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")},
		model.MiMo:                          {filepath.Join(home, ".local", "share", "mimocode", "mimocode.db")},
		model.Qoder:                         {filepath.Join(home, ".qoder", "projects")},
		model.QoderCN:                       {filepath.Join(home, ".qoder-cn", "projects")},
		model.OpenCode:                      {filepath.Join(home, ".local", "share", "opencode", "opencode.db")},
	}
	wantCount := 0
	for _, paths := range expect {
		wantCount += len(paths)
	}
	if len(result.Roots) != wantCount {
		t.Fatalf("fixed candidate count: got %d, want %d", len(result.Roots), wantCount)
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

func TestZCodeFileOverrideAndIsolation(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	file := filepath.Join(root, "custom database.sqlite")
	if err := os.WriteFile(file, []byte("probe only"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZCODE_SESSION_DB_PATH", " \t"+file+"\u00a0")
	t.Setenv("ZCODE_SESSION_DB", filepath.Join(root, "ignored"))
	env := CaptureStartupEnv()
	ctx := ContextForHome(root, env)
	rows := Resolve(ctx, settings.Default()).Roots
	var found bool
	for _, row := range rows {
		if row.App == model.ZCode && row.DisplayPath == file {
			found = row.State == Ready && row.SelectedForCollection()
		}
	}
	if !found {
		t.Fatalf("exact file override missing: %+v", rows)
	}
	for _, row := range Resolve(ContextForAcceptance(root, env), settings.Default()).Roots {
		if row.DiscoveryPath() == file {
			t.Fatal("host override in acceptance scope")
		}
	}
}

func TestZCodeMissingAndExplicitFilesKeepSeparateDiscoveryStates(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	main := filepath.Join(root, "a.sqlite")
	other := filepath.Join(root, "b.sqlite")
	for _, file := range []string{main, other} {
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := ContextForHome(root, StartupEnv{ZCodeDB: other, ZCodeDBSet: true})
	ctx.DefaultRoots = map[model.AgentKind][]string{model.ZCode: {main, strings.ToUpper(main), zcodeDB(filepath.Join(root, "missing"))}}
	result := Resolve(ctx, settings.Default())
	want := map[ProbeState]int{Ready: 2, Missing: 1}
	for _, row := range result.Roots {
		want[row.State]--
	}
	if len(result.Roots) != 3 || want[Ready] != 0 || want[Missing] != 0 {
		t.Fatal(result.Roots)
	}
	ctx.Env.ZCodeDBPath, ctx.Env.ZCodeDBPathSet = "relative.sqlite", true
	result = Resolve(ctx, settings.Default())
	if result.ZCodeIgnoredEnv != "ZCODE_SESSION_DB_PATH" || !result.ZCodeEnvPreference {
		t.Fatal(result)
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

func TestDisabledDeepSeekHarnessSkipsFilesystem(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	defaultRoot := filepath.Join(home, ".dsh", "sessions")
	envHome := filepath.Join(home, "custom")
	manual := filepath.Join(home, "manual")
	var probes, lookups []string
	ctx := Context{
		Home:         home,
		Env:          StartupEnv{DSHHome: envHome},
		DefaultRoots: map[model.AgentKind][]string{model.DeepSeekHarness: {defaultRoot}},
		Probe: func(path string) RootProbe {
			probes = append(probes, path)
			return RootProbe{State: Ready, Canonical: path}
		},
	}
	// Exclusion and alias comparisons can touch disk independently of Probe.
	original := canonicalLedgerPath
	t.Cleanup(func() { canonicalLedgerPath = original })
	canonicalLedgerPath = func(path string) (string, error) {
		lookups = append(lookups, path)
		return path, nil
	}
	cfg := settings.Default()
	cfg.Sources.DeepSeekHarness = &settings.SourceConfig{
		Enabled:           false,
		AutoDiscover:      true,
		ExcludedAutoPaths: []string{filepath.Join(home, "other")},
		AdditionalPaths:   []settings.AdditionalSourcePath{{Path: manual, Enabled: true}},
	}
	disabled := Resolve(ctx, cfg)
	if len(probes) != 0 || len(lookups) != 0 {
		t.Errorf("disabled DeepSeek Harness probed %q and resolved %q", probes, lookups)
	}
	if len(disabled.Roots) != 3 {
		t.Fatalf("lost disabled candidates: %+v", disabled.Roots)
	}
	for _, row := range disabled.Roots {
		if row.IdentityConfirmed || row.EffectiveEnabled || row.SelectedForCollection() {
			t.Errorf("disabled candidate was verified or selected: %+v", row)
		}
	}

	probes = nil
	cfg.Sources.DeepSeekHarness.Enabled = true
	enabled := Resolve(ctx, cfg)
	if len(probes) != 3 || len(enabled.Roots) != 3 {
		t.Fatalf("expected all three roots after re-enabling: %q, %+v", probes, enabled.Roots)
	}
	for _, row := range enabled.Roots {
		if !row.IdentityConfirmed || !row.SelectedForCollection() {
			t.Errorf("re-enabled candidate was not verified and selected: %+v", row)
		}
	}
}

func TestDSHHome(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	for _, p := range []string{"~", "~/custom", "~\\custom", filepath.Join(home, "custom"), "relative", " "} {
		t.Setenv("DSH_HOME", p)
		ctx := ContextForHome(home, CaptureStartupEnv())
		ctx.Probe = func(s string) RootProbe { return RootProbe{State: Ready, Canonical: s} }
		r := Resolve(ctx, settings.Default())
		var found bool
		for _, row := range r.Roots {
			if row.App != "deepseek-harness" || row.Origins[0].Kind != EnvOrigin {
				continue
			}
			want := filepath.Join(home, "custom", "sessions")
			if p == "~" {
				want = filepath.Join(home, "sessions")
			}
			if row.DisplayPath != want {
				t.Errorf("got %q for %q", row.DisplayPath, p)
			}
			found = true
		}
		if found != (p != "relative" && p != " ") {
			t.Errorf("environment candidate for %q = %v", p, found)
		}
	}
}
