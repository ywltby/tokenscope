package integration_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortSourceOverlapIncludesImplicitDefaultAndArchivedRoots(t *testing.T) {
	home := filepath.Join(testutil.RecycledTempDir(t), "home")
	d := discovery.ContextForHome(home, discovery.StartupEnv{})
	d.Probe = func(path string) discovery.RootProbe {
		if !strings.HasPrefix(filepath.Clean(path), home+string(filepath.Separator)) {
			t.Fatalf("unexpected non-fixture probe %q", path)
		}
		return discovery.RootProbe{State: discovery.Ready, Canonical: filepath.Clean(path)}
	}
	claude := filepath.Join(home, ".claude", "projects")
	active := filepath.Join(home, ".codex", "sessions")
	archive := filepath.Join(home, ".codex", "archived_sessions")
	// The modern resolver sorts by canonical key, as the frozen Rust
	// resolver does. The older effective_source_dirs helper used input order.
	want := map[model.AgentKind][]string{
		model.ClaudeCode: {claude}, model.Codex: {archive, active},
		model.WorkBuddy:       {filepath.Join(home, ".workbuddy", "projects")},
		model.WorkBuddyAI:     {filepath.Join(home, ".workbuddy-ai", "projects")},
		model.AntigravityCLI:  {filepath.Join(home, ".gemini", "antigravity-cli")},
		model.CodeBuddyCLI:    {filepath.Join(home, ".codebuddy", "projects")},
		model.DeepSeekHarness: {filepath.Join(home, ".dsh", "sessions")},
		model.ZCode:           {filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")},
		model.MiMo:            {filepath.Join(home, ".local", "share", "mimocode", "mimocode.db")},
		model.Qoder:           {filepath.Join(home, ".qoder", "projects")},
		model.QoderCN:         {filepath.Join(home, ".qoder-cn", "projects")},
		model.OpenCode:        {filepath.Join(home, ".local", "share", "opencode", "opencode.db")},
	}
	resolved := discovery.Resolve(d, settings.Settings{})
	var enabled = make(map[model.AgentKind][]string)
	for _, row := range resolved.Roots {
		if !row.SelectedForCollection() || !row.IdentityConfirmed || len(row.Origins) != 1 || row.Origins[0].Kind != discovery.DefaultOrigin {
			t.Fatalf("implicit default was disabled or synthesized: %+v", row)
		}
		enabled[row.App] = append(enabled[row.App], row.DisplayPath)
	}
	if !reflect.DeepEqual(enabled, want) {
		t.Fatalf("default/implicit roots=%v want %v", enabled, want)
	}
	rootCount := len(resolved.Roots)
	cfg := settings.Settings{Sources: settings.AgentSources{Claude: &settings.SourceConfig{Enabled: false, AutoDiscover: true}}}
	resolved = discovery.Resolve(d, cfg)
	for _, row := range resolved.Roots {
		if row.SelectedForCollection() != (row.App != model.ClaudeCode) {
			t.Fatalf("explicit disable must remove only Claude from active default claims: %+v", row)
		}
	}
	for _, tc := range []struct {
		path          string
		wantContested int
	}{{active, 2}, {filepath.Dir(active), 3}} {
		cfg.Sources.Claude = &settings.SourceConfig{Enabled: true, Dir: &tc.path, LegacyFormat: true}
		rows := discovery.Resolve(d, cfg).Roots
		contested := 0
		for _, row := range rows {
			if row.ConflictWith != "" {
				if row.SelectedForCollection() || row.App != model.Codex && row.App != model.ClaudeCode {
					t.Fatalf("overlap must quarantine both participating apps only: %+v", row)
				}
				contested++
			}
		}
		if len(rows) != rootCount || contested != tc.wantContested {
			t.Fatalf("explicit %q vs implicit Codex defaults: roots=%d contested=%d want %d", tc.path, len(rows), contested, tc.wantContested)
		}
	}
	for _, tc := range []struct {
		candidate, existing string
		kind                settings.AdditionalPathRejectKind
	}{
		{strings.ToUpper(claude) + string(filepath.Separator), claude, settings.AdditionalPathAlreadyExists},
		{active, active, settings.AdditionalPathAlreadyExists},
		{filepath.Dir(active), active, settings.AdditionalPathNested},
		{filepath.Dir(active), archive, settings.AdditionalPathNested},
	} {
		var found *settings.AdditionalPathReject
		if err := settings.CheckAdditionalPath([]string{tc.existing}, tc.candidate); !errors.As(err, &found) || found.Kind != tc.kind || found.Existing != tc.existing {
			t.Errorf("manual candidate %q vs effective peer %q: %v", tc.candidate, tc.existing, err)
		}
	}
	if err := settings.CheckAdditionalPath([]string{active, archive}, active+"-independent"); err != nil {
		t.Fatalf("component-boundary near miss must save: %v", err)
	}
}

func TestPortSourceOverlapPreservesSeparateColdWarmCacheAndQuarantinesBoth(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	shared := filepath.Join(root, "contested")
	nested := filepath.Join(shared, "deep")
	claude := filepath.Join(root, "independent-claude")
	codex := filepath.Join(root, "independent-codex")
	portWrite(t, filepath.Join(shared, "project", "contested-claude.jsonl"), portClaudeLine("never-claude", 900, root))
	portWrite(t, filepath.Join(nested, "rollout-never.jsonl"), portCodexFixture("never-codex", "unpriced-codex", "2026-07-11T01:00:00Z", root, 800, 7, 0, 0))
	portWrite(t, filepath.Join(claude, "project", "independent.jsonl"), portClaudeLine("one", 11, root))
	portWrite(t, filepath.Join(codex, "rollout-independent.jsonl"), portCodexFixture("two", "unpriced-codex", "2026-07-11T01:00:00Z", root, 23, 3, 0, 0))
	service := portService(t)
	ctx := context.Background()
	for i, alias := range []string{shared, shared + string(filepath.Separator), strings.ToUpper(shared), nested} {
		opts := portReportOptions(filepath.Join(root, "owned-conflict"), nil)
		opts.Discovery = &discovery.Context{Home: root, DefaultRoots: map[model.AgentKind][]string{
			model.ClaudeCode: {shared, claude}, model.Codex: {alias},
		}}
		view, err := service.Summary(ctx, opts)
		if err != nil || view.Totals.Requests != 1 || view.Totals.Tokens.Input.String() != "11" ||
			len(view.Sources) != 1 || len(view.Warnings) != 1 || !strings.Contains(view.Warnings[0], "跨应用来源根重叠") {
			t.Fatalf("overlap case %d %q: %+v %v", i, alias, view, err)
		}
		service.Release(view.QueryID)
		info, err := service.CacheStats(ctx, opts)
		if err != nil || info.Files != 1 || info.Events != 1 {
			t.Fatalf("only the uncontested file and fact may enter the cache: %+v %v", info, err)
		}
	}
	opts := portReportOptions(filepath.Join(root, "owned-split"), []report.SourcePlan{
		{Agent: model.ClaudeCode, Root: claude}, {Agent: model.Codex, Root: codex},
	})
	var starts report.CacheInfo
	for i := range 2 {
		view, err := service.Summary(ctx, opts)
		if err != nil || view.Totals.Requests != 2 || view.Totals.Tokens.Input.String() != "34" || len(view.Warnings) != 0 {
			t.Fatalf("separate roots round %d: %+v %v", i, view, err)
		}
		service.Release(view.QueryID)
		info, err := service.CacheStats(ctx, opts)
		if err != nil || info.Files != 2 || info.Events != 2 || i == 1 && starts != info {
			t.Fatalf("independent cold/warm history differs: first=%+v current=%+v err=%v", starts, info, err)
		}
		starts = info
	}
}
