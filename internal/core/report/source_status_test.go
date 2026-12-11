package report

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

func statusFind(t *testing.T, all []SourceStatus, app model.AgentKind) SourceStatus {
	t.Helper()
	for _, s := range all {
		if s.Agent == app {
			return s
		}
	}
	t.Fatalf("missing %s status in %+v", app, all)
	return SourceStatus{}
}

func statusContext(t *testing.T, env discovery.StartupEnv, states map[string]discovery.ProbeState) discovery.Context {
	t.Helper()
	home, err := filepath.Abs(filepath.Join("fixture-no-read", "home"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := discovery.ContextForHome(home, env)
	ctx.Probe = func(path string) discovery.RootProbe {
		if state, ok := states[path]; ok {
			out := discovery.RootProbe{State: state, Detail: "not public metadata"}
			if state == discovery.Ready {
				out.Canonical = path
			}
			return out
		}
		return discovery.RootProbe{State: discovery.Missing}
	}
	return ctx
}

func TestZCodeStatusWalkCannotRestoreDiscoveryObservationFromBeforeNewNotice(t *testing.T) {
	config := statusContext(t, discovery.StartupEnv{}, nil)
	cfg := settings.Default()
	source := settings.DefaultSourceConfig()
	source.AdditionalPaths = []settings.AdditionalSourcePath{{Path: filepath.Join(config.Home, "missing-zcode"), Enabled: true}}
	cfg.Sources.ZCode = &source
	opts := SummaryOptions{DataDir: filepath.Join(config.Home, "state"), Settings: cfg, Discovery: &config}
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	ready := SourceStatus{Agent: model.ZCode, Dir: config.DefaultRoots[model.ZCode][0], Enabled: true, Exists: true, Files: 1, State: "ready"}
	before := CollectionSnapshot{zcodeDiscovery: ready}
	first := svc.updateZCodeDiagnostics(opts.DataDir, &before)
	if first == nil {
		t.Fatal("the initial scoped discovery did not publish")
	}
	ready.Files++
	var newer CollectionSnapshot
	config.Probe = func(string) discovery.RootProbe {
		if newer.zcodeRuntimeRevision == 0 {
			// Publish a new discovery-only notice once the old read has taken
			// its fence but before it completes the filesystem walk.
			newer.zcodeDiscovery = ready
			change := svc.updateZCodeDiagnostics(opts.DataDir, &newer)
			if change == nil || change.Revision <= first.Revision || newer.zcodeRuntimeRevision != before.zcodeRuntimeRevision {
				t.Fatalf("failed to publish a newer discovery-only change: %+v", change)
			}
		}
		return discovery.RootProbe{State: discovery.Missing}
	}
	rows, err := svc.SourceStatuses(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	observed := statusFind(t, rows, model.ZCode)
	if observed.State != "missing" || !slices.ContainsFunc(observed.Diagnostics, func(fault SourceFault) bool { return fault.Kind == FaultMissing }) ||
		newer.zcodeRuntimeRevision == 0 {
		t.Fatalf("fixture did not return a superseded missing observation: %+v", observed)
	}
	if change := svc.updateZCodeDiagnostics(opts.DataDir, &CollectionSnapshot{zcodeDiscovery: ready}); change != nil {
		t.Fatalf("a superseded status walk polluted the new discovery baseline: %+v", change)
	}
}

func statusSyntheticRow(app model.AgentKind, path string, probe discovery.ProbeState, origin discovery.OriginKind, enabled bool) discovery.ResolvedRoot {
	return discovery.ResolvedRoot{App: app, DisplayPath: path, IdentityKey: path, State: probe,
		IdentityConfirmed: probe == discovery.Ready, EffectiveEnabled: enabled,
		Origins: []discovery.RootOrigin{{Kind: origin, ConfigPath: path, Enabled: enabled}}}
}

func TestSourceStatusDefaultMissingVsLegacyExplicitAndManual(t *testing.T) {
	cfg := settings.Default()
	ctx := statusContext(t, discovery.StartupEnv{}, nil)
	result := BuildSourceStatuses(cfg, discovery.Resolve(ctx, cfg), nil)
	if len(result) != 7 || result[5].Agent != model.CodeBuddyCLI || result[6].Agent != model.ZCode {
		t.Fatal(result)
	}
	for _, s := range result {
		raw, err := json.Marshal(s)
		if err != nil || s.State != "not_installed" || s.Exists || !s.Enabled || s.Files != 0 ||
			!strings.HasPrefix(s.Dir, ctx.Home) || strings.Contains(string(raw), "diagnostics") {
			t.Fatalf("default not installed = %+v, %s (%v)", s, raw, err)
		}
	}

	legacy, manual := filepath.Join(ctx.Home, "legacy"), filepath.Join(ctx.Home, "manual")
	cfg.Sources.Claude = &settings.SourceConfig{Enabled: true, LegacyFormat: true, Dir: &legacy}
	cfg.Sources.WorkBuddy = &settings.SourceConfig{Enabled: true, AdditionalPaths: []settings.AdditionalSourcePath{{Path: manual, Enabled: true}}}
	got := BuildSourceStatuses(cfg, discovery.Resolve(ctx, cfg), nil)
	for _, exp := range []struct {
		app  model.AgentKind
		path string
	}{{model.ClaudeCode, legacy}, {model.WorkBuddy, manual}} {
		s := statusFind(t, got, exp.app)
		if s.State != "missing" || s.Dir != exp.path || s.Exists ||
			!slices.Equal(s.Diagnostics, []SourceFault{{Kind: FaultMissing, Path: exp.path}}) {
			t.Fatalf("explicit missing %s = %+v", exp.app, s)
		}
	}
}

func TestSourceStatusTreatsOnlyCodexEnvironmentRootsAsOnePair(t *testing.T) {
	cfg := settings.Default()
	base := statusContext(t, discovery.StartupEnv{}, nil).Home
	envRoot := filepath.Join(base, "custom-codex")
	for _, healthyLeaf := range []string{"sessions", "archived_sessions"} {
		t.Run(healthyLeaf, func(t *testing.T) {
			healthy := filepath.Join(envRoot, healthyLeaf)
			missingLeaf := "sessions"
			if healthyLeaf == missingLeaf {
				missingLeaf = "archived_sessions"
			}
			missing := filepath.Join(envRoot, missingLeaf)
			states := map[string]discovery.ProbeState{filepath.Join(base, ".codex", "sessions"): discovery.Ready}
			ctx := statusContext(t, discovery.StartupEnv{CodexHome: envRoot, CodexHomeSet: true}, states)
			before := statusFind(t, BuildSourceStatuses(cfg, discovery.Resolve(ctx, cfg), nil), model.Codex)
			if before.State != "missing" || len(before.Diagnostics) != 2 || len(before.Dir) <= len(envRoot) {
				t.Fatalf("default root incorrectly suppressed missing env pair: %+v", before)
			}
			states[healthy] = discovery.Ready
			ok := statusFind(t, BuildSourceStatuses(cfg, discovery.Resolve(ctx, cfg), nil), model.Codex)
			if ok.State != "empty" || !ok.Exists || len(ok.Diagnostics) != 0 {
				t.Fatalf("healthy env sibling did not suppress env-only absence: %+v", ok)
			}
			manual := cfg
			manual.Sources.Codex = &settings.SourceConfig{Enabled: true, AutoDiscover: true,
				AdditionalPaths: []settings.AdditionalSourcePath{{Path: missing, Enabled: true}}}
			warn := statusFind(t, BuildSourceStatuses(manual, discovery.Resolve(ctx, manual), nil), model.Codex)
			if warn.State != "missing" || warn.Dir != missing ||
				!slices.Equal(warn.Diagnostics, []SourceFault{{Kind: FaultMissing, Path: missing}}) {
				t.Fatalf("manual additional proof was suppressed: %+v", warn)
			}
		})
	}
}

func TestSourceStatusReportsIgnoredCodeBuddyEnvironmentWithoutDisablingDefault(t *testing.T) {
	env := discovery.StartupEnv{CodeBuddyConfigDir: " relative/profile ", CodeBuddyConfigDirSet: true}
	home := statusContext(t, env, nil).Home
	ready := map[string]discovery.ProbeState{filepath.Join(home, ".codebuddy", "projects"): discovery.Ready}
	for _, tc := range []struct {
		name, wantState              string
		enabled, automatic, isolated bool
		states                       map[string]discovery.ProbeState
		wantFault                    bool
	}{
		{name: "default missing", wantState: "not_installed", enabled: true, automatic: true, wantFault: true},
		{name: "default readable", wantState: "empty", enabled: true, automatic: true, states: ready, wantFault: true},
		{name: "source disabled", wantState: "disabled", automatic: true, states: ready},
		{name: "automatic disabled", wantState: "disabled", enabled: true, states: ready},
		{name: "isolated", enabled: true, automatic: true, isolated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := settings.Default()
			cfg.Sources.CodeBuddyCLI = &settings.SourceConfig{Enabled: tc.enabled, AutoDiscover: tc.automatic}
			ctx := statusContext(t, env, tc.states)
			ctx.Env.AcceptanceIsolated = tc.isolated
			got := statusFind(t, BuildSourceStatuses(cfg, discovery.Resolve(ctx, cfg), nil), model.CodeBuddyCLI)
			var want []SourceFault
			if tc.wantFault {
				want = []SourceFault{{Kind: FaultCodeBuddyEnvIgnored, Path: "CODEBUDDY_CONFIG_DIR"}}
			}
			if (tc.wantState != "" && (got.State != tc.wantState || got.Dir != filepath.Join(home, ".codebuddy", "projects"))) ||
				!slices.Equal(got.Diagnostics, want) {
				t.Fatalf("state=%s dir=%s faults=%+v, want state=%s faults=%+v", got.State, got.Dir, got.Diagnostics, tc.wantState, want)
			}
		})
	}
}

func TestSourceStatusPriorityAndRepresentativeTitleKeepAllDiagnostics(t *testing.T) {
	const app = model.ClaudeCode
	rows := []discovery.ResolvedRoot{
		statusSyntheticRow(app, "0-empty", discovery.Ready, discovery.DefaultOrigin, true),
		statusSyntheticRow(app, "1-conflict-no-permission", discovery.NoPermission, discovery.ManualOrigin, true),
		statusSyntheticRow(app, "2-ready-conflict", discovery.Ready, discovery.ManualOrigin, true),
		statusSyntheticRow(app, "3-missing", discovery.Missing, discovery.ManualOrigin, true),
		statusSyntheticRow(app, "4-file-conflict", discovery.Ready, discovery.ManualOrigin, true),
		statusSyntheticRow(app, "5-inaccessible", discovery.NotADirectory, discovery.ManualOrigin, true),
		statusSyntheticRow(app, "6-disabled-path", discovery.NotADirectory, discovery.ManualOrigin, false),
	}
	rows[1].ConflictWith, rows[2].ConflictWith = "rival-1", "rival-2"
	resolved := discovery.ResolvedSources{Roots: rows}
	cfg := settings.Default()
	list := func(obs []SourceRootObservation) SourceStatus {
		return statusFind(t, BuildSourceStatuses(cfg, resolved, obs), app)
	}
	ordinary := list(nil)
	wantOrder := []SourceFault{
		{Kind: FaultRootConflict, Path: rows[1].DisplayPath, Peer: rows[1].ConflictWith},
		{Kind: FaultUnreadable, Path: rows[1].DisplayPath},
		{Kind: FaultRootConflict, Path: rows[2].DisplayPath, Peer: rows[2].ConflictWith},
		{Kind: FaultNotDirectory, Path: rows[5].DisplayPath},
		{Kind: FaultMissing, Path: rows[3].DisplayPath},
	}
	if ordinary.State != "conflict" || ordinary.Dir != rows[2].DisplayPath || !ordinary.Exists ||
		!slices.Equal(ordinary.Diagnostics, wantOrder) {
		t.Fatalf("root conflict state/order: %+v want=%+v", ordinary, wantOrder)
	}
	headline := ordinary.RepresentativeFirstDiagnostics()
	if !slices.Equal(headline, []SourceFault{wantOrder[2], wantOrder[0], wantOrder[1], wantOrder[3], wantOrder[4]}) ||
		!slices.Equal(ordinary.Diagnostics, wantOrder) {
		t.Fatalf("representative alert priority = %+v, backend = %+v", headline, ordinary.Diagnostics)
	}
	raw, err := json.Marshal(ordinary)
	if err != nil || !strings.Contains(string(raw), "\"peer\":\"rival-2\"") || strings.Contains(string(raw), "\"peer\":\"\"") ||
		strings.Contains(string(raw), "not public metadata") {
		t.Fatalf("structured faults wire = %s, %v", raw, err)
	}
	full := list([]SourceRootObservation{{RootIndex: 4, FileConflict: true}})
	if full.State != "conflict" || full.Dir != rows[4].DisplayPath || full.Diagnostics[0] != (SourceFault{Kind: FaultFileConflict, Path: rows[4].DisplayPath}) {
		t.Fatalf("file conflict not first: %+v", full)
	}
	mixed := list([]SourceRootObservation{{RootIndex: 0, Files: 2}, {RootIndex: 4, FileConflict: true}, {RootIndex: 6, Files: 99}})
	if mixed.State != "ready" || mixed.Dir != rows[0].DisplayPath || mixed.Files != 2 ||
		!slices.Equal(mixed.Diagnostics, full.Diagnostics) || !slices.Equal(mixed.RepresentativeFirstDiagnostics(), mixed.Diagnostics) {
		t.Fatalf("healthy files concealed a separate fault or included a disabled root: %+v", mixed)
	}
	rows[1].EffectiveEnabled, rows[2].EffectiveEnabled = false, false
	denied := list(nil)
	if denied.State != "inaccessible" || denied.Dir != rows[5].DisplayPath ||
		!slices.Equal(denied.Diagnostics, []SourceFault{{Kind: FaultNotDirectory, Path: rows[5].DisplayPath}, {Kind: FaultMissing, Path: rows[3].DisplayPath}}) {
		t.Fatalf("inaccessibility was hidden by other roots: %+v", denied)
	}
}

func TestArbitrateSourceClaimsKeepsSameAppMinimumRootAndQuarantinesPeers(t *testing.T) {
	rows := []discovery.ResolvedRoot{
		statusSyntheticRow(model.ClaudeCode, "Z-claimer", discovery.Ready, discovery.ManualOrigin, true),
		statusSyntheticRow(model.ClaudeCode, "a-claimer", discovery.Ready, discovery.ManualOrigin, true),
		statusSyntheticRow(model.AntigravityCLI, "ag-profile", discovery.Ready, discovery.ManualOrigin, true),
		statusSyntheticRow(model.WorkBuddy, "disabled", discovery.Ready, discovery.ManualOrigin, false),
	}
	resolved := discovery.ResolvedSources{Roots: rows}
	got := ArbitrateSourceClaims(resolved, []SourceFileClaim{
		{RootIndex: 2, Path: "ag-shared.jsonl", Identity: "b-conflicting"},
		{RootIndex: 0, Path: "claude-b-shared.jsonl", Identity: "b-conflicting"},
		{RootIndex: 1, Path: "a-dupe.jsonl", Identity: "only-own-agent"},
		{RootIndex: 0, Path: "z-dupe.jsonl", Identity: "only-own-agent"},
		{RootIndex: 1, Path: "a-second.jsonl", Identity: "only-one-file"},
		{RootIndex: 1, Path: "claude-a-shared.jsonl", Identity: "a-conflicting"},
		{RootIndex: 2, Path: "ag-a-shared.jsonl", Identity: "a-conflicting"},
		{RootIndex: 3, Path: "disabled.jsonl", Identity: "only-one-file"},
	})
	want := [][]string{nil, {"a-dupe.jsonl", "a-second.jsonl"}, nil, nil}
	if !reflect.DeepEqual(got.FilesByRoot, want) {
		t.Fatalf("ownership output: %v want %v", got.FilesByRoot, want)
	}
	if want := []SourceRootObservation{
		{RootIndex: 0, FileConflict: true}, {RootIndex: 1, Files: 2, FileConflict: true}, {RootIndex: 2, FileConflict: true},
	}; !slices.Equal(got.Observations, want) {
		t.Fatalf("ownership recipient statuses: %+v, want %+v", got.Observations, want)
	}
	if len(got.Warnings) != 2 || !strings.Contains(got.Warnings[0], "claude-a-shared.jsonl") ||
		!strings.Contains(got.Warnings[1], "claude-b-shared.jsonl") ||
		!strings.Contains(got.Warnings[0], "antigravity-cli 与 claude-code") {
		t.Fatalf("warning not stable or representative does not respect original root order: %+v", got.Warnings)
	}
}
