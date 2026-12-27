package discovery_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func syntheticHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.Abs("synthetic-discovery-home")
	if err != nil {
		t.Fatal(err)
	}
	return home
}

func discoveryRoot(t *testing.T, resolved discovery.ResolvedSources, app model.AgentKind, path string) discovery.ResolvedRoot {
	t.Helper()
	for _, root := range resolved.Roots {
		if root.App == app && root.DisplayPath == path {
			return root
		}
	}
	t.Fatalf("missing %s root %q in %+v", app, path, resolved.Roots)
	return discovery.ResolvedRoot{}
}

func discoveryPaths(resolved discovery.ResolvedSources, app model.AgentKind) map[string]bool {
	paths := map[string]bool{}
	for _, root := range resolved.Roots {
		if root.App == app {
			paths[root.DisplayPath] = true
		}
	}
	return paths
}

func manualPaths(paths ...string) *settings.SourceConfig {
	source := &settings.SourceConfig{Enabled: true}
	for _, path := range paths {
		source.AdditionalPaths = append(source.AdditionalPaths, settings.AdditionalSourcePath{Path: path, Enabled: true})
	}
	return source
}

func readyProbe(path string) discovery.RootProbe {
	return discovery.RootProbe{State: discovery.Ready, Canonical: path}
}

func TestDefaultRootsAndStartupEnvironmentSnapshot(t *testing.T) {
	home := syntheticHome(t)
	codexEnv, claudeEnv := filepath.Join(home, "custom-codex"), filepath.Join(home, "custom-claude")
	defaultClaude := filepath.Join(home, ".claude", "projects")
	codexSessions := filepath.Join(codexEnv, "sessions")
	defaultCodex := filepath.Join(home, ".codex", "sessions")
	ambient := filepath.Join(home, "not-in-the-startup-snapshot")
	t.Setenv("CODEX_HOME", ambient)
	t.Setenv("CLAUDE_CONFIG_DIR", ambient)
	t.Setenv("CODEBUDDY_CONFIG_DIR", ambient)
	buddyEnv := filepath.Join(home, "custom-buddy")
	ctx := discovery.Context{
		Home: home,
		Env:  discovery.StartupEnv{CodexHome: " " + codexEnv + " ", ClaudeConfigDir: claudeEnv, CodeBuddyConfigDir: buddyEnv},
		Probe: func(path string) discovery.RootProbe {
			if strings.HasPrefix(path, ambient) {
				t.Fatalf("resolution reread ambient environment: %q", path)
			}
			if path == codexSessions || path == defaultClaude {
				return readyProbe(path)
			}
			return discovery.RootProbe{State: discovery.Missing}
		},
	}
	got := discovery.Resolve(ctx, settings.Settings{})
	for app, want := range map[model.AgentKind]map[string]bool{
		model.ClaudeCode:     {defaultClaude: true, filepath.Join(claudeEnv, "projects"): true},
		model.Codex:          {defaultCodex: true, filepath.Join(home, ".codex", "archived_sessions"): true, codexSessions: true, filepath.Join(codexEnv, "archived_sessions"): true},
		model.WorkBuddy:      {filepath.Join(home, ".workbuddy", "projects"): true},
		model.WorkBuddyAI:    {filepath.Join(home, ".workbuddy-ai", "projects"): true},
		model.AntigravityCLI: {filepath.Join(home, ".gemini", "antigravity-cli"): true},
		model.CodeBuddyCLI:   {filepath.Join(home, ".codebuddy", "projects"): true, filepath.Join(buddyEnv, "projects"): true},
		model.Qoder:          {filepath.Join(home, ".qoder", "projects"): true},
		model.QoderCN:        {filepath.Join(home, ".qoder-cn", "projects"): true},
	} {
		if have := discoveryPaths(got, app); !reflect.DeepEqual(have, want) {
			t.Errorf("%s roots = %v, want %v", app, have, want)
		}
	}
	if root := discoveryRoot(t, got, model.ClaudeCode, defaultClaude); root.MappingPath != filepath.Join(home, ".claude.json") || !root.SelectedForCollection() {
		t.Errorf("default Claude root and known mapping = %+v", root)
	}
	if root := discoveryRoot(t, got, model.ClaudeCode, filepath.Join(claudeEnv, "projects")); root.MappingPath != "" || root.HiddenByDefaultMissing() || root.SelectedForCollection() {
		t.Errorf("missing Claude environment root should stay visible without a guessed mapping: %+v", root)
	}
	if root := discoveryRoot(t, got, model.Codex, codexSessions); !root.SelectedForCollection() || !root.IdentityConfirmed {
		t.Errorf("ready Codex env sessions root = %+v", root)
	}
	if root := discoveryRoot(t, got, model.Codex, filepath.Join(codexEnv, "archived_sessions")); root.State != discovery.Missing || root.HiddenByDefaultMissing() || root.SelectedForCollection() {
		t.Errorf("missing sibling of ready Codex env sessions should stay visible: %+v", root)
	}
	if root := discoveryRoot(t, got, model.Codex, defaultCodex); !root.HiddenByDefaultMissing() || root.IdentityConfirmed || root.SelectedForCollection() {
		t.Errorf("missing default-only Codex root = %+v", root)
	}
	if next := discovery.Resolve(ctx, settings.Settings{}); got.Signature == "" || got.Signature != next.Signature {
		t.Errorf("same effective roots yielded unstable signatures %q and %q", got.Signature, next.Signature)
	}

	ctx.Env = discovery.StartupEnv{CodexHome: "relative-codex", ClaudeConfigDirSet: true}
	bad := discovery.Resolve(ctx, settings.Settings{})
	if len(discoveryPaths(bad, model.Codex)) != 2 || len(discoveryPaths(bad, model.ClaudeCode)) != 1 {
		t.Fatalf("an invalid snapshot supplied roots: %+v", bad.Roots)
	}
	if root := discoveryRoot(t, bad, model.Codex, defaultCodex); !strings.Contains(strings.Join(root.Diagnostics, "\n"), "相对路径") {
		t.Errorf("relative Codex home diagnostic missing from %+v", root)
	}
	if root := discoveryRoot(t, bad, model.ClaudeCode, defaultClaude); !strings.Contains(strings.Join(root.Diagnostics, "\n"), "空串") {
		t.Errorf("explicit empty Claude home diagnostic missing from %+v", root)
	}
}

func TestCanonicalAliasesComposeOriginsAndTotalSwitch(t *testing.T) {
	home := syntheticHome(t)
	def := filepath.Join(home, ".claude", "projects")
	alias := filepath.Join(home, "manual-claude")
	canonical := filepath.Join(home, "canonical-claude")
	source := manualPaths(alias)
	source.AutoDiscover = true
	source.ExcludedAutoPaths = []string{def}
	s := settings.Settings{Sources: settings.AgentSources{Claude: source}}
	ctx := discovery.Context{Home: home, Probe: func(path string) discovery.RootProbe {
		if path == def || path == alias {
			return readyProbe(canonical)
		}
		return discovery.RootProbe{State: discovery.Missing}
	}}
	got := discovery.Resolve(ctx, s)
	if paths := discoveryPaths(got, model.ClaudeCode); !reflect.DeepEqual(paths, map[string]bool{def: true}) {
		t.Fatalf("confirmed aliases were not deduplicated: %v", paths)
	}
	root := discoveryRoot(t, got, model.ClaudeCode, def)
	if !root.IdentityConfirmed || root.IdentityKey == "" || root.MappingPath != filepath.Join(home, ".claude.json") || !root.EffectiveEnabled || !root.SelectedForCollection() {
		t.Errorf("merged root lost identity, mapping or manual selection: %+v", root)
	}
	if len(root.Origins) != 2 || root.Origins[0].ConfigPath != def || root.Origins[0].Enabled || root.Origins[1].ConfigPath != alias || !root.Origins[1].Enabled {
		t.Errorf("independent origin choices were lost: %+v", root.Origins)
	}
	source.Enabled = false
	off := discoveryRoot(t, discovery.Resolve(ctx, s), model.ClaudeCode, def)
	if off.EffectiveEnabled || off.SelectedForCollection() || !reflect.DeepEqual(off.Origins, root.Origins) {
		t.Errorf("application switch changed origin choices or failed to disable root: %+v", off)
	}
	source.Enabled = true
	source.AdditionalPaths[0].Enabled = false
	last := discovery.Resolve(ctx, s)
	disabled := discoveryRoot(t, last, model.ClaudeCode, def)
	if disabled.EffectiveEnabled || disabled.SelectedForCollection() || last.Signature == got.Signature {
		t.Errorf("last origin disabled but root/signature unchanged: %+v (%q)", disabled, last.Signature)
	}
}

func TestDiscoverySignatureMatchesFrozenRustMaterial(t *testing.T) {
	const configured = `C:\TokenScopeSynthetic\项目\configured`
	const canonical = `C:\TokenScopeSynthetic\项目\projects`
	const mapping = `C:\TokenScopeSynthetic\claude.json`
	ctx := discovery.Context{
		DefaultRoots:  map[model.AgentKind][]string{model.ClaudeCode: {configured}},
		ClaudeMapping: mapping,
		Probe: func(path string) discovery.RootProbe {
			if path != configured {
				t.Fatalf("unexpected probe %q", path)
			}
			return readyProbe(canonical)
		},
	}
	// v0.11.0 hashes the UTF-8 candidate with its enabled origin, before
	// applying the application-level switch or ownership conflicts.
	s := settings.Settings{Sources: settings.AgentSources{Claude: &settings.SourceConfig{AutoDiscover: true}}}
	got := discovery.Resolve(ctx, s)
	if got.Signature != "f25ebe4747ba6c5c" {
		t.Errorf("Rust candidate signature = %q, want f25ebe4747ba6c5c", got.Signature)
	}
	if row := discoveryRoot(t, got, model.ClaudeCode, configured); row.EffectiveEnabled || row.SelectedForCollection() {
		t.Errorf("configured app was disabled, even though candidate signature includes an enabled origin: %+v", row)
	}
}

func TestManualMissingAndInvalidPathsAreStillReportedForCollection(t *testing.T) {
	home := syntheticHome(t)
	missing, invalid, inaccessible := filepath.Join(home, "missing"), filepath.Join(home, "file"), filepath.Join(home, "denied")
	defaultDenied := filepath.Join(home, ".claude", "projects")
	ctx := discovery.Context{Home: home, Probe: func(path string) discovery.RootProbe {
		switch path {
		case invalid:
			return discovery.RootProbe{State: discovery.NotADirectory, Detail: "synthetic file"}
		case inaccessible, defaultDenied:
			return discovery.RootProbe{State: discovery.NoPermission, Detail: "synthetic denial"}
		default:
			return discovery.RootProbe{State: discovery.Missing}
		}
	}}
	s := settings.Settings{Sources: settings.AgentSources{Codex: manualPaths(missing, invalid, inaccessible)}}
	got := discovery.Resolve(ctx, s)
	for path, state := range map[string]discovery.ProbeState{missing: discovery.Missing, invalid: discovery.NotADirectory, inaccessible: discovery.NoPermission} {
		if root := discoveryRoot(t, got, model.Codex, path); root.State != state || !root.SelectedForCollection() || root.HiddenByDefaultMissing() {
			t.Errorf("explicit %s row should be selected for diagnostics: %+v", path, root)
		}
	}
	if root := discoveryRoot(t, got, model.ClaudeCode, defaultDenied); root.State != discovery.NoPermission || !root.SelectedForCollection() || root.HiddenByDefaultMissing() {
		t.Errorf("automatic inaccessible row should still be selected for diagnostics: %+v", root)
	}
}

func TestCrossApplicationClaimsUseCanonicalComponentBoundaries(t *testing.T) {
	home := syntheticHome(t)
	base := filepath.Join(home, "shared")
	inside := filepath.Join(base, "nested")
	miss := filepath.Join(home, "shared-sibling")
	claude, codex := filepath.Join(home, "claude-config"), filepath.Join(home, "codex-config")
	for _, tc := range []struct {
		name, claudeCanonical, codexCanonical string
		disableCodex, bothConflict            bool
	}{
		{"same canonical path", base, strings.ToUpper(base), false, true},
		{"Claude parent", base, inside, false, true},
		{"Codex parent", inside, base, false, true},
		{"similar component", base, miss, false, false},
		{"disabled origin is not a claim", base, inside, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := discovery.Context{Home: home, Probe: func(path string) discovery.RootProbe {
				switch path {
				case claude:
					return readyProbe(tc.claudeCanonical)
				case codex:
					return readyProbe(tc.codexCanonical)
				default:
					return discovery.RootProbe{State: discovery.Missing}
				}
			}}
			codexConfig := manualPaths(codex)
			codexConfig.AdditionalPaths[0].Enabled = !tc.disableCodex
			s := settings.Settings{Sources: settings.AgentSources{Claude: manualPaths(claude), Codex: codexConfig}}
			got := discovery.Resolve(ctx, s)
			for _, claim := range []struct {
				app            model.AgentKind
				path, peerPath string
				wantSelected   bool
			}{
				{model.ClaudeCode, claude, codex, !tc.bothConflict},
				{model.Codex, codex, claude, !tc.bothConflict && !tc.disableCodex},
			} {
				root := discoveryRoot(t, got, claim.app, claim.path)
				wantPeer := ""
				if tc.bothConflict {
					wantPeer = claim.peerPath
				}
				if root.ConflictWith != wantPeer || root.SelectedForCollection() != claim.wantSelected {
					t.Errorf("claim %+v: conflict and collection = %q/%v, want %q/%v", root, root.ConflictWith, root.SelectedForCollection(), wantPeer, claim.wantSelected)
				}
			}
		})
	}
}

func TestSameApplicationNestedRootWarnsWithoutDroppingChild(t *testing.T) {
	home := syntheticHome(t)
	base := filepath.Join(home, "parent")
	child := filepath.Join(base, "nested")
	other := filepath.Join(base, "separate")
	ctx := discovery.Context{Home: home, Probe: readyProbe}
	s := settings.Settings{Sources: settings.AgentSources{Claude: manualPaths(base, child)}}
	before := discovery.Resolve(ctx, s)
	if parent := discoveryRoot(t, before, model.ClaudeCode, base); !parent.SelectedForCollection() {
		t.Errorf("same-application parent unexpectedly suppressed: %+v", parent)
	}
	if nested := discoveryRoot(t, before, model.ClaudeCode, child); !nested.SelectedForCollection() || nested.ConflictWith != "" || !strings.Contains(strings.Join(nested.Diagnostics, "\n"), "重叠") {
		t.Errorf("same-application nested claim should warn and stay selected: %+v", nested)
	}
	s.Sources.Codex = manualPaths(other)
	after := discovery.Resolve(ctx, s)
	if parent := discoveryRoot(t, after, model.ClaudeCode, base); parent.SelectedForCollection() || parent.ConflictWith != other {
		t.Errorf("parent should conflict with other application's nested claim: %+v", parent)
	}
	if nested := discoveryRoot(t, after, model.ClaudeCode, child); !nested.SelectedForCollection() || nested.ConflictWith != "" {
		t.Errorf("unrelated child must not inherit parent's conflict: %+v", nested)
	}
}

func TestAcceptanceRejectsEscapesBeforeProbing(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	isolation := filepath.Join(root, "acceptance")
	home := filepath.Join(root, "simulated-host")
	inside := filepath.Join(isolation, "default-claude")
	manual := filepath.Join(isolation, "manual")
	outside := filepath.Join(home, "outside")
	for _, path := range []string{inside, manual, outside} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	outsideAlias := filepath.Join(isolation, "outside-linked-directory")
	if err := os.Symlink(outside, outsideAlias); err != nil {
		t.Fatal(err)
	}
	var probes []string
	ctx := discovery.Context{
		Home: home,
		DefaultRoots: map[model.AgentKind][]string{
			model.ClaudeCode: {inside}, model.Codex: {outside},
		},
		Env:            discovery.StartupEnv{AcceptanceIsolated: true, CodexHome: outside, ClaudeConfigDir: inside},
		AcceptanceRoot: isolation,
		Probe: func(path string) discovery.RootProbe {
			probes = append(probes, path)
			if !strings.EqualFold(path, inside) && !strings.EqualFold(path, manual) {
				t.Fatalf("acceptance probed an unapproved path %q", path)
			}
			return readyProbe(path)
		},
	}
	sep := string(filepath.Separator)
	outsideDotDot := isolation + sep + ".." + sep + "simulated-host" + sep + "outside"
	source := manualPaths(manual, outside, outsideAlias, outsideDotDot)
	source.AutoDiscover = true
	s := settings.Settings{Sources: settings.AgentSources{Claude: source}}
	got := discovery.Resolve(ctx, s)
	if len(probes) != 2 {
		t.Errorf("acceptance probes = %q, want only legal default and manual roots", probes)
	}
	for _, path := range []string{inside, manual} {
		if legal := discoveryRoot(t, got, model.ClaudeCode, path); !legal.SelectedForCollection() {
			t.Errorf("eligible isolated root not selected: %+v", legal)
		}
	}
	for _, row := range got.Roots {
		if row.SelectedForCollection() && !strings.EqualFold(row.DisplayPath, inside) && !strings.EqualFold(row.DisplayPath, manual) {
			t.Errorf("acceptance selected an illegal row: %+v", row)
		}
	}
	if auto := discoveryRoot(t, got, model.ClaudeCode, inside); !strings.Contains(strings.Join(auto.Diagnostics, "\n"), "验收隔离") {
		t.Errorf("escaping manual path diagnostic missing: %+v", auto)
	}

	ctx.Env.AcceptanceIsolated = false
	probes = nil
	withoutFlag := discovery.Resolve(ctx, s)
	if !reflect.DeepEqual(withoutFlag, got) || len(probes) != 2 {
		t.Errorf("same validated acceptance root with implicit flag produced different rows or probes: %+v, %q", withoutFlag, probes)
	}

	ctx.Env.AcceptanceIsolated = true
	ctx.AcceptanceRoot = ""
	probes = nil
	for _, row := range discovery.Resolve(ctx, s).Roots {
		if row.SelectedForCollection() {
			t.Errorf("acceptance without a validated root selected %+v", row)
		}
	}
	if len(probes) != 0 {
		t.Errorf("acceptance without a validated root probed %q", probes)
	}
}

func TestLegacyConfiguredPathAndCodexEnvironmentReplacement(t *testing.T) {
	home := syntheticHome(t)
	customClaude, customCodex := filepath.Join(home, "custom-claude"), filepath.Join(home, "custom-codex")
	ctx := discovery.Context{Home: home, Env: discovery.StartupEnv{CodexHome: customCodex}, Probe: readyProbe}
	s := settings.Settings{Sources: settings.AgentSources{
		Claude: &settings.SourceConfig{Enabled: true, Dir: &customClaude, LegacyFormat: true},
		Codex:  &settings.SourceConfig{Enabled: true, AutoDiscover: true, LegacyFormat: true},
	}}
	old := discovery.Resolve(ctx, s)
	if have := discoveryPaths(old, model.ClaudeCode); !reflect.DeepEqual(have, map[string]bool{customClaude: true}) {
		t.Fatalf("legacy dir did not replace Claude defaults: %v", have)
	}
	if row := discoveryRoot(t, old, model.ClaudeCode, customClaude); row.MappingPath != "" || !row.SelectedForCollection() {
		t.Errorf("legacy arbitrary Claude directory guessed a mapping or ignored its enabled switch: %+v", row)
	}
	if have := discoveryPaths(old, model.Codex); !reflect.DeepEqual(have, map[string]bool{filepath.Join(customCodex, "sessions"): true, filepath.Join(customCodex, "archived_sessions"): true}) {
		t.Errorf("legacy environment did not replace Codex defaults: %v", have)
	}
	s.Sources.Codex.LegacyFormat = false
	if have := discoveryPaths(discovery.Resolve(ctx, s), model.Codex); len(have) != 4 {
		t.Errorf("current configuration should retain both Codex default and environment roots: %v", have)
	}
}
