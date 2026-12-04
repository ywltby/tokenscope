package discovery_test

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortSourceDiscoveryNewDirectoryAndMeaningfulSignature(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	ctx := discovery.ContextForHome(home, discovery.StartupEnv{})
	claude := filepath.Join(home, ".claude", "projects")
	codex := filepath.Join(home, ".codex", "sessions")
	absent := discovery.Resolve(ctx, settings.Settings{})
	r := discoveryRoot(t, absent, model.ClaudeCode, claude)
	if r.State != discovery.Missing || !r.HiddenByDefaultMissing() || r.IdentityConfirmed {
		t.Fatalf("initial root did not start missing: %+v", r)
	}
	if err := os.MkdirAll(claude, 0700); err != nil {
		t.Fatal(err)
	}
	appeared := discovery.Resolve(ctx, settings.Settings{})
	r = discoveryRoot(t, appeared, model.ClaudeCode, claude)
	if r.State != discovery.Ready || r.HiddenByDefaultMissing() || !r.IdentityConfirmed || !r.SelectedForCollection() || appeared.Signature == absent.Signature {
		t.Fatalf("reused resolver failed to reprobe new directory: %+v, signatures %s vs %s", r, absent.Signature, appeared.Signature)
	}
	if _, err := hex.DecodeString(appeared.Signature); err != nil || len(appeared.Signature) != 16 {
		t.Fatalf("signature should be 16 hex digits: %q, %v", appeared.Signature, err)
	}
	if repeated := discovery.Resolve(ctx, settings.Settings{}); repeated.Signature != appeared.Signature {
		t.Fatalf("identical repeated state changed signature: %q", repeated.Signature)
	}
	denied := false
	ctx.Probe = func(path string) discovery.RootProbe {
		if denied && path == codex {
			return discovery.RootProbe{State: discovery.NoPermission, Detail: "denied synthetic test"}
		}
		return discovery.FilesystemProbe(path)
	}
	denied = true
	changed := discovery.Resolve(ctx, settings.Settings{})
	if row := discoveryRoot(t, changed, model.Codex, codex); row.State != discovery.NoPermission || changed.Signature == appeared.Signature {
		t.Fatalf("changed probe state was absent from result signature: %+v", row)
	}
	denied = false
	extra := filepath.Join(home, "extra")
	cfg := manualPaths(extra)
	cfg.AutoDiscover = true
	withManual := discovery.Resolve(ctx, settings.Settings{Sources: settings.AgentSources{Claude: cfg}})
	if row := discoveryRoot(t, withManual, model.ClaudeCode, extra); row.State != discovery.Missing || row.HiddenByDefaultMissing() || withManual.Signature == appeared.Signature {
		t.Fatalf("new missing manual choice changed neither visible origin nor signature: %+v", row)
	}
}

func TestPortSourceDiscoveryLegacyAcceptanceDiscardsEnvAndGatesAllFallbacks(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	isolated, host := filepath.Join(root, "scope"), filepath.Join(root, "synthetic-env")
	outside := filepath.Join(host, "projects")
	env := discovery.StartupEnv{CodexHome: host, ClaudeConfigDir: host}
	iso := discovery.ContextForAcceptance(isolated, env)
	claudeDefault := iso.DefaultRoots[model.ClaudeCode][0]
	codexDefaults := iso.DefaultRoots[model.Codex]
	for _, p := range []string{outside, claudeDefault, codexDefaults[0], filepath.Join(host, "sessions")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	var allowedProbes []string
	iso.Probe = func(path string) discovery.RootProbe {
		allowedProbes = append(allowedProbes, path)
		switch {
		case strings.EqualFold(path, isolated):
		case strings.HasPrefix(strings.ToLower(path), strings.ToLower(isolated)+string(os.PathSeparator)):
		default:
			t.Fatalf("scope guard actually probed outside: %q", path)
		}
		return discovery.FilesystemProbe(path)
	}
	for _, legacy := range []bool{false, true} {
		cfg := settings.Settings{Sources: settings.AgentSources{Codex: &settings.SourceConfig{AutoDiscover: true, Enabled: true, LegacyFormat: legacy}}}
		got := discovery.Resolve(iso, cfg)
		if !reflect.DeepEqual(discoveryPaths(got, model.Codex), map[string]bool{codexDefaults[0]: true, codexDefaults[1]: true}) {
			t.Fatalf("acceptance Codex legacy=%t paths=%v", legacy, discoveryPaths(got, model.Codex))
		}
		for _, p := range codexDefaults {
			r := discoveryRoot(t, got, model.Codex, p)
			diag := strings.Join(r.Diagnostics, "\n")
			if len(r.Origins) != 1 || r.Origins[0].Kind != discovery.DefaultOrigin || !strings.Contains(diag, "CODEX_HOME") || !strings.Contains(diag, "已忽略") ||
				(legacy && !strings.Contains(diag, "v1 语义")) {
				t.Fatalf("legacy=%t bad acceptance default evidence: %+v", legacy, r)
			}
		}
		claude := discoveryRoot(t, got, model.ClaudeCode, claudeDefault)
		if !strings.Contains(strings.Join(claude.Diagnostics, "\n"), "CLAUDE_CONFIG_DIR") || !claude.SelectedForCollection() {
			t.Fatalf("modern Claude retained unrelated env or lost safe default: %+v", claude)
		}
	}
	plain := discovery.ContextForHome(filepath.Join(root, "ordinary"), env)
	cfg := settings.Settings{Sources: settings.AgentSources{Codex: &settings.SourceConfig{Enabled: true, LegacyFormat: true}}}
	ordinary := discovery.Resolve(plain, cfg)
	want := map[string]bool{filepath.Join(host, "sessions"): true, filepath.Join(host, "archived_sessions"): true}
	if !reflect.DeepEqual(discoveryPaths(ordinary, model.Codex), want) {
		t.Fatalf("ordinary legacy mode lost its env replacement: %v", discoveryPaths(ordinary, model.Codex))
	}
	legacyExplicit := &settings.SourceConfig{Enabled: true, LegacyFormat: true, Dir: &outside}
	cfg.Sources.Claude = legacyExplicit
	inside := discoveryRoot(t, discovery.Resolve(iso, cfg), model.ClaudeCode, claudeDefault)
	if !inside.SelectedForCollection() || !strings.Contains(strings.Join(inside.Diagnostics, "\n"), "已忽略") || inside.MappingPath != iso.ClaudeMapping {
		t.Fatalf("rejected legacy path didn't fall back to safe default/mapping: %+v", inside)
	}
	// Even an injected fallback which happens to exist cannot be probed.
	iso.DefaultRoots[model.ClaudeCode] = []string{outside}
	refused := discoveryRoot(t, discovery.Resolve(iso, cfg), model.ClaudeCode, outside)
	if refused.EffectiveEnabled || refused.SelectedForCollection() || refused.State != discovery.Missing ||
		!strings.Contains(strings.Join(refused.Diagnostics, "\n"), "已停用") {
		t.Fatalf("outside default placeholder not denied before probing: %+v", refused)
	}
	for _, badRoot := range []string{"", filepath.Join(root, "absent-root"), filepath.Join(outside, "synthetic-file")} {
		if strings.HasSuffix(badRoot, "synthetic-file") {
			if err := os.WriteFile(badRoot, []byte("non-directory"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		iso.AcceptanceRoot = badRoot
		allowedProbes = nil
		for _, r := range discovery.Resolve(iso, cfg).Roots {
			if r.EffectiveEnabled || r.SelectedForCollection() || r.State == discovery.Ready {
				t.Fatalf("invalid isolated anchor %q provided a ready row: %+v", badRoot, r)
			}
		}
		if len(allowedProbes) != 0 {
			t.Fatalf("probed candidates with invalid isolated anchor %q: %v", badRoot, allowedProbes)
		}
	}
}

func TestPortSourceDiscoveryDefaultEnvManualLabelsAndClaudeMappingPriority(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	extra := filepath.Join(home, "extra")
	claudeEnv := filepath.Join(home, "cfg")
	codexEnv := filepath.Join(home, ".codex")
	ctx := discovery.ContextForHome(home, discovery.StartupEnv{ClaudeConfigDir: claudeEnv, CodexHome: codexEnv})
	claudeDefault := ctx.DefaultRoots[model.ClaudeCode][0]
	codexDefault := ctx.DefaultRoots[model.Codex][0]
	claudeConfig, codexConfig := manualPaths(extra, claudeDefault), manualPaths(codexDefault)
	claudeConfig.AutoDiscover, codexConfig.AutoDiscover = true, true
	for _, p := range []string{extra, claudeDefault, codexDefault, filepath.Join(claudeEnv, "projects")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	results := discovery.Resolve(ctx, settings.Settings{Sources: settings.AgentSources{Claude: claudeConfig, Codex: codexConfig}})
	codex := discoveryRoot(t, results, model.Codex, codexDefault)
	var kinds []discovery.OriginKind
	for _, r := range codex.Origins {
		kinds = append(kinds, r.Kind)
	}
	if !slices.Equal(kinds, []discovery.OriginKind{discovery.DefaultOrigin, discovery.EnvOrigin, discovery.ManualOrigin}) || codex.Origins[1].EnvVar != "CODEX_HOME" || !codex.SelectedForCollection() {
		t.Fatalf("same root didn't retain all ordered origin labels: %+v", codex)
	}
	claude := discoveryRoot(t, results, model.ClaudeCode, claudeDefault)
	if claude.MappingPath != ctx.ClaudeMapping || !strings.Contains(strings.Join(claude.Diagnostics, "\n"), "默认绑定") {
		t.Fatalf("combined default/manual lost verified A03 mapping binding: %+v", claude)
	}
	envRow := discoveryRoot(t, results, model.ClaudeCode, filepath.Join(claudeEnv, "projects"))
	manual := discoveryRoot(t, results, model.ClaudeCode, extra)
	if envRow.MappingPath != "" || !strings.Contains(strings.Join(envRow.Diagnostics, "\n"), "未核实") ||
		manual.MappingPath != "" || !strings.Contains(strings.Join(manual.Diagnostics, "\n"), "A03") {
		t.Fatalf("guessing mapping for alternate roots: env=%+v manual=%+v", envRow, manual)
	}
}

func TestPortSourceDiscoveryWorkBuddyAndAntigravityFixedRootsIgnoreDecoys(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	ctx := discovery.ContextForHome(home, discovery.StartupEnv{})
	wb := filepath.Join(home, ".workbuddy", "projects")
	wba := filepath.Join(home, ".workbuddy-ai", "projects")
	ag := filepath.Join(home, ".gemini", "antigravity-cli")
	for _, p := range []string{wb, wba, filepath.Join(ag, "brain"), filepath.Join(home, ".gemini", "antigravity", "brain"), filepath.Join(home, ".gemini", "antigravity-ide", "brain"), filepath.Join(home, ".gemini", "antigravity-acp", "brain")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	base := discovery.Resolve(ctx, settings.Settings{})
	for agent, path := range map[model.AgentKind]string{model.WorkBuddy: wb, model.WorkBuddyAI: wba, model.AntigravityCLI: ag} {
		row := discoveryRoot(t, base, agent, path)
		if !reflect.DeepEqual(discoveryPaths(base, agent), map[string]bool{path: true}) || !row.SelectedForCollection() || !row.IdentityConfirmed ||
			len(row.Origins) != 1 || row.Origins[0].Kind != discovery.DefaultOrigin {
			t.Fatalf("fixed source roots escaped defined anchor: %s %+v", agent, row)
		}
	}
	for _, wbConfig := range []*settings.SourceConfig{{Enabled: false, AutoDiscover: true}, {Enabled: true, AutoDiscover: false}} {
		status := discovery.Resolve(ctx, settings.Settings{Sources: settings.AgentSources{WorkBuddy: wbConfig}})
		if r := discoveryRoot(t, status, model.WorkBuddy, wb); r.SelectedForCollection() || r.EffectiveEnabled {
			t.Fatalf("disabled WB remains selected: %+v", r)
		}
	}
	broad := filepath.Dir(wb)
	cross := discovery.Resolve(ctx, settings.Settings{Sources: settings.AgentSources{Claude: manualPaths(broad)}})
	for agent, path := range map[model.AgentKind]string{model.ClaudeCode: broad, model.WorkBuddy: wb} {
		if r := discoveryRoot(t, cross, agent, path); r.ConflictWith == "" || r.SelectedForCollection() {
			t.Fatalf("cross-agent nested source didn't refuse both: %s %+v", agent, r)
		}
	}
	claude := filepath.Join(home, ".claude", "projects")
	if r := discoveryRoot(t, base, model.ClaudeCode, claude); !r.HiddenByDefaultMissing() {
		t.Fatalf("default-only missing candidate must be hideable: %+v", r)
	}
	if err := os.Rename(wb, filepath.Join(home, "removed-synthetic-wb")); err != nil {
		t.Fatal(err)
	}
	if r := discoveryRoot(t, discovery.Resolve(ctx, settings.Settings{}), model.WorkBuddy, wb); r.State != discovery.Missing || !r.HiddenByDefaultMissing() {
		t.Fatalf("missing WorkBuddy default is eligible to hide: %+v", r)
	}
}

func TestPortSourceDiscoveryFailedMigrationKeepsLegacyCodexEnvironmentPairVisible(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	home := filepath.Join(root, "synthetic-profile")
	path := filepath.Join(root, "settings.toml")
	const original = "[sources.claude]\nenabled = false\ndir = \"missing-legacy-claude\"\n[sources.codex]\ndir = \"\"\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := settings.MigrateSourcePathsWith(path, settings.SourceMigrationContext{Home: home, CWD: root}); err == nil || out.Changed || !strings.Contains(err.Error(), "sources.claude.dir") {
		t.Fatalf("bad unrelated source path must hold entire old config: %+v, %v", out, err)
	}
	have, err := os.ReadFile(path)
	if err != nil || string(have) != original {
		t.Fatalf("failed migration changed original bytes: %q, %v", have, err)
	}
	cfg, err := settings.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := cfg.SourceConfig(model.Codex)
	if !legacy.LegacyFormat || legacy.Dir == nil || *legacy.Dir != "" {
		t.Fatalf("original legacy-mode empty dir not parsed as such: %+v", legacy)
	}
	for _, member := range []string{"sessions", "archived_sessions"} {
		t.Run(member, func(t *testing.T) {
			custom := filepath.Join(root, "codex-home-"+member)
			ctx := discovery.ContextForHome(home, discovery.StartupEnv{CodexHome: custom})
			if err := os.MkdirAll(ctx.DefaultRoots[model.Codex][0], 0700); err != nil {
				t.Fatal(err)
			}
			ctx.Probe = func(path string) discovery.RootProbe {
				if path == "missing-legacy-claude" {
					return discovery.RootProbe{State: discovery.Missing}
				}
				if !strings.HasPrefix(strings.ToLower(path), strings.ToLower(root)+string(os.PathSeparator)) {
					t.Fatalf("resolver attempted out-of-fixture scope: %s", path)
				}
				return discovery.FilesystemProbe(path)
			}
			check := func(state, known string) {
				t.Helper()
				rows := discovery.Resolve(ctx, cfg)
				for _, leaf := range []string{"sessions", "archived_sessions"} {
					d := filepath.Join(custom, leaf)
					row := discoveryRoot(t, rows, model.Codex, d)
					if len(row.Origins) != 1 || row.Origins[0].Kind != discovery.EnvOrigin || row.Origins[0].EnvVar != "CODEX_HOME" {
						t.Fatalf("failed migration changed source provenance: %+v", row)
					}
				}
				if len(discoveryPaths(rows, model.Codex)) != 2 {
					t.Fatalf("legacy Codex enabled extra default or environment roots: %+v", rows)
				}
				statuses := report.BuildSourceStatuses(cfg, rows, nil)
				for _, s := range statuses {
					if s.Agent == model.Codex {
						if s.State != state || s.Files != 0 || filepath.Dir(s.Dir) != custom || (known != "" && s.Dir != known) {
							t.Fatalf("wrong state/representative directory after failed migration: %+v", s)
						}
						return
					}
				}
				t.Fatalf("Codex status missing: %+v", statuses)
			}
			check("missing", "")
			present := filepath.Join(custom, member)
			if err := os.MkdirAll(present, 0700); err != nil {
				t.Fatal(err)
			}
			check("empty", present)
		})
	}
}
