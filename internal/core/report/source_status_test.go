package report

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestSourceDiscoveryWarningOwnershipFollowsFilteredSnapshot(t *testing.T) {
	app := model.CodeBuddyCLI
	root := discovery.ResolvedRoot{App: app, DisplayPath: "bad", State: discovery.NotADirectory}
	live := []SourceStatus{{Agent: app, Diagnostics: []SourceFault{{Kind: FaultNotDirectory, Path: root.DisplayPath}}}}
	if !discoveryCoversRoot(root, live) {
		t.Fatal("missing classified root")
	}
	other := []SourceStatus{{Agent: model.ZCode, Diagnostics: live[0].Diagnostics}}
	if discoveryCoversRoot(root, other) || discoveryCoversRoot(root, []SourceStatus{{Agent: app}}) {
		t.Fatal("unrelated status covered a root fault")
	}
	root.State = discovery.Ready
	if discoveryCoversRoot(root, live) {
		t.Fatal("suppressed errors from within a ready directory")
	}
	root.State, root.DisplayPath = discovery.NotADirectory, "elsewhere"
	if discoveryCoversRoot(root, live) {
		t.Fatal("suppressed a different root")
	}

	snapshot := CollectionSnapshot{Warnings: []CollectionWarning{
		{Agent: model.ZCode, Message: "unrelated", discovery: true},
		{Message: "global"},
		{Agent: app, Message: "same", discovery: true},
		{Agent: app, Message: "same"},
	}}
	warnings, owners := snapshot.warningMessages(&app)
	summary := SummaryReport{Warnings: warnings, warningSources: owners}
	if !slices.Equal(summary.Warnings, []string{"global", "same", "same"}) ||
		!summary.WarningCoveredBySource(1, live) || !summary.WarningCoveredBySource(1, []SourceStatus{{Agent: app}}) ||
		summary.WarningCoveredBySource(1, nil) || summary.WarningCoveredBySource(1, other) ||
		summary.WarningCoveredBySource(0, live) || summary.WarningCoveredBySource(2, live) {
		t.Fatal("discovery ownership must follow the exact filtered warning, not its text")
	}
	wire, err := json.Marshal(summary)
	if err != nil || !strings.Contains(string(wire), `"warnings":["global","same","same"]`) || strings.Contains(string(wire), "warningSources") {
		t.Fatalf("discovery bookkeeping changed serialized diagnostics: %s, %v", wire, err)
	}
}

func assertSharedWarningOwners(t *testing.T, summary SummaryReport, text string, apps ...model.AgentKind) {
	t.Helper()
	var count int
	for i, warn := range summary.Warnings {
		if !strings.Contains(warn, text) {
			continue
		}
		count++
		if summary.WarningCoveredBySource(i, nil) || summary.WarningCoveredBySource(i, []SourceStatus{{Agent: model.WorkBuddyAI}}) {
			t.Errorf("unrelated status hid %q", warn)
		}
		for _, app := range apps {
			if !summary.WarningCoveredBySource(i, []SourceStatus{{Agent: app, Enabled: true, State: "empty"}}) ||
				!summary.WarningCoveredBySource(i, []SourceStatus{{Agent: app, State: "disabled"}}) {
				t.Errorf("%s did not supersede its own conflict: %s", app, warn)
			}
		}
	}
	if count != 1 {
		t.Errorf("expected a single frozen %q warning, got %v", text, summary.Warnings)
	}
}

func TestCrossAppWarningWithSeveralPeers(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	parent := filepath.Join(home, "projects")
	childA, childB := filepath.Join(parent, "first"), filepath.Join(parent, "second")
	for _, dir := range []string{childA, childB} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	service := NewService(ServiceConfig{})
	defer service.Close()
	opts := SummaryOptions{DataDir: filepath.Join(home, "owned"), Settings: settings.Default(), Discovery: &discovery.Context{
		Home: home, DefaultRoots: map[model.AgentKind][]string{model.ClaudeCode: {parent}, model.CodeBuddyCLI: {childA}, model.Codex: {childB}},
	}}
	for _, tc := range []struct {
		app           model.AgentKind
		first, second bool
	}{
		{model.ClaudeCode, true, true}, {model.CodeBuddyCLI, true, false}, {model.Codex, false, true}, {model.WorkBuddyAI, false, false},
	} {
		opts.Agent = &tc.app
		r, err := service.Summary(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		service.Release(r.QueryID)
		// Both frozen warnings are global even for a filtered query. Only
		// a live participant may supersede each one in the dashboard.
		for path, covered := range map[string]bool{childA: tc.first, childB: tc.second} {
			index := slices.IndexFunc(r.Warnings, func(w string) bool { return strings.Contains(w, path) })
			if index < 0 || r.WarningCoveredBySource(index, []SourceStatus{{Agent: tc.app}}) != covered {
				t.Errorf("%s: missing warning or incorrect ownership for %s: %v", tc.app, path, r.Warnings)
			}
		}
	}
}

func TestCrossAppRootWarningFollowsBothOwners(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	parent := filepath.Join(home, "parent")
	child := filepath.Join(parent, "projects")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	service := NewService(ServiceConfig{})
	defer service.Close()
	for _, root := range []string{parent, child} {
		opts := SummaryOptions{DataDir: filepath.Join(home, "data"), Settings: settings.Default(), Discovery: &discovery.Context{
			Home: home, DefaultRoots: map[model.AgentKind][]string{model.ClaudeCode: {parent}, model.CodeBuddyCLI: {root}},
		}}
		for _, filter := range []model.AgentKind{"", model.ClaudeCode, model.CodeBuddyCLI} {
			if filter != "" {
				opts.Agent = &filter
			}
			summary, err := service.Summary(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			service.Release(summary.QueryID)
			assertSharedWarningOwners(t, summary, "跨应用来源根重叠", model.ClaudeCode, model.CodeBuddyCLI)
		}
	}
}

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

func TestSourceDiscoveryScopedToCheckedApplicationsAndStore(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	states := map[string]discovery.ProbeState{}
	config := statusContext(t, discovery.StartupEnv{}, states)
	extra := filepath.Join(config.Home, "cb-extra")
	cfg := settings.Default()
	cb := settings.DefaultSourceConfig()
	cb.AdditionalPaths = []settings.AdditionalSourcePath{{Path: extra, Enabled: true}}
	cfg.Sources.CodeBuddyCLI = &cb
	svc := NewService(ServiceConfig{Tracker: collectionstatus.New()})
	defer svc.Close()
	opts := SummaryOptions{DataDir: root, Discovery: &config, Settings: cfg}
	round := func(o SummaryOptions, want bool) {
		t.Helper()
		if _, _, err := svc.CollectOnly(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		last := svc.Tracker().Snapshot()
		change := last.SourceDiagnosticsChange
		if last.Changed || (change != nil) != want || change != nil && change.DataDir != o.DataDir {
			t.Fatalf("app=%v scope=%s expected diagnostic change=%v, got %+v, round=%+v", o.Agent, o.DataDir, want, change, last)
		}
	}
	round(opts, true)
	round(opts, false)
	states[extra] = discovery.NotADirectory
	rows, err := svc.SourceStatuses(t.Context(), opts)
	if err != nil || statusFind(t, rows, model.CodeBuddyCLI).State != "inaccessible" {
		t.Fatalf("intervening independent status: %v/%v", rows, err)
	}
	other := opts
	other.DataDir = filepath.Join(root, "another-store")
	round(other, true)
	delete(states, extra)
	only := opts
	app := model.Codex
	only.Agent = &app
	round(only, false)
	app = model.CodeBuddyCLI
	round(only, true)
	round(only, false)
	round(opts, false)
	states[extra] = discovery.NotADirectory
	app = model.Codex
	round(only, false)
	round(opts, true)
	round(opts, false)
	delete(states, extra)
	round(opts, true)
	round(opts, false)
}

// No notice is queued if a collection confirms the last healthy state.
// A concurrent walk can still be returning an older filesystem fault.
func TestCodeBuddyLateWalkAcrossUnchangedCollection(t *testing.T) {
	for _, checked := range []model.AgentKind{model.CodeBuddyCLI, model.Codex} {
		t.Run(checked.String(), func(t *testing.T) {
			home := testutil.RecycledTempDir(t)
			config := discovery.ContextForHome(home, discovery.StartupEnv{})
			project := config.DefaultRoots[model.CodeBuddyCLI][0]
			if err := os.MkdirAll(filepath.Join(project, "example"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(project, "example", "main.jsonl"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			opts := SummaryOptions{DataDir: filepath.Join(home, "state"), Settings: settings.Default(), Discovery: &config}
			svc := NewService(ServiceConfig{})
			defer svc.Close()
			healthy := func() discovery.RootProbe { return discovery.RootProbe{State: discovery.Ready, Canonical: project} }
			config.Probe = func(path string) discovery.RootProbe {
				if path == project {
					return healthy()
				}
				return discovery.RootProbe{State: discovery.Missing}
			}
			read := func() []SourceStatus {
				t.Helper()
				rows, err := svc.SourceStatuses(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				return rows
			}
			rows := read()
			ready := statusFind(t, rows, model.CodeBuddyCLI)
			if ready.State != "ready" || ready.Files != 1 {
				t.Fatalf("fixture = %+v", ready)
			}
			svc.updateSourceDiagnostics(opts.DataDir, &CollectionSnapshot{discoveryRows: rows})
			probes := 0
			config.Probe = func(path string) discovery.RootProbe {
				if path != project {
					return discovery.RootProbe{State: discovery.Missing}
				}
				probes++
				if probes == 1 {
					// Return the earlier NotADirectory result only after the
					// overlapping successful collection has committed.
					confirmed := []SourceStatus{statusFind(t, rows, checked)}
					if change := svc.updateSourceDiagnostics(opts.DataDir, &CollectionSnapshot{discoveryRows: confirmed}); change != nil {
						t.Fatalf("unchanged collection sent a notice: %+v", change)
					}
					return discovery.RootProbe{State: discovery.NotADirectory}
				}
				return healthy()
			}
			got := statusFind(t, read(), model.CodeBuddyCLI)
			next := svc.updateSourceDiagnostics(opts.DataDir, &CollectionSnapshot{discoveryRows: []SourceStatus{ready}})
			if checked == model.CodeBuddyCLI {
				if !got.sameDiscovery(ready) || next != nil || probes != 2 {
					t.Fatalf("late fault replaced a confirmed healthy source: %+v, notice=%+v probes=%d", got, next, probes)
				}
			} else if got.State != "inaccessible" || next == nil || probes != 1 {
				t.Fatalf("unrelated collection hid the intervening fault: %+v, notice=%+v probes=%d", got, next, probes)
			}
		})
	}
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
	before := CollectionSnapshot{discoveryRows: []SourceStatus{ready}}
	first := svc.updateSourceDiagnostics(opts.DataDir, &before)
	if first == nil {
		t.Fatal("the initial scoped discovery did not publish")
	}
	ready.Files++
	var newer CollectionSnapshot
	config.Probe = func(string) discovery.RootProbe {
		if newer.zcodeRuntimeRevision == 0 {
			// Publish a new discovery-only notice once the old read has taken
			// its fence but before it completes the filesystem walk.
			newer.discoveryRows = []SourceStatus{ready}
			change := svc.updateSourceDiagnostics(opts.DataDir, &newer)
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
	if change := svc.updateSourceDiagnostics(opts.DataDir, &CollectionSnapshot{discoveryRows: []SourceStatus{ready}}); change != nil {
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
	want := []model.AgentKind{model.ClaudeCode, model.Codex, model.WorkBuddy, model.WorkBuddyAI, model.AntigravityCLI, model.AntigravityIDE, model.CodeBuddyCLI, model.ZCode, model.DeepSeekHarness, model.MiMo, model.Qoder, model.QoderCN, model.OpenCode}
	if len(result) != len(want) {
		t.Fatal(result)
	}
	for i, s := range result {
		if s.Agent != want[i] {
			t.Fatalf("source %d = %s, want %s", i, s.Agent, want[i])
		}
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if s.Agent == model.AntigravityIDE {
			if s.State != "disabled" || s.Enabled || s.Exists || s.Files != 0 || s.Dir != "" || strings.Contains(string(raw), "diagnostics") {
				t.Fatalf("legacy IDE default = %+v, %s", s, raw)
			}
			continue
		}
		if s.State != "not_installed" || s.Exists || !s.Enabled || s.Files != 0 ||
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
