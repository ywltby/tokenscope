package discovery_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

func TestPortSourceRowChoicesRemainStableAcrossDisableRemoveAndEnable(t *testing.T) {
	home := syntheticHome(t)
	c := discovery.ContextForHome(home, discovery.StartupEnv{})
	path := c.DefaultRoots[model.ClaudeCode][0]
	manualPath := path + string(filepath.Separator)
	other := filepath.Join(home, "unrelated")
	c.Probe = func(p string) discovery.RootProbe {
		if filepath.Clean(p) == filepath.Clean(path) {
			return readyProbe(path)
		}
		return readyProbe(filepath.Clean(p))
	}
	cfg := settings.DefaultSourceConfig()
	cfg.AdditionalPaths = []settings.AdditionalSourcePath{{Path: manualPath, Enabled: true}, {Path: other, Enabled: false}}
	set := settings.Default()
	set.Sources.Claude = &cfg
	initial := discovery.Resolve(c, set)
	row := discoveryRoot(t, initial, model.ClaudeCode, path)
	if !row.EffectiveEnabled || len(row.Origins) != 2 || !discovery.RowExists(initial.Roots, model.ClaudeCode, row.IdentityKey) || discovery.RowExists(initial.Roots, model.Codex, row.IdentityKey) {
		t.Fatalf("initial merged identity %+v", row)
	}
	paths := discovery.RowConfigPaths{Auto: []string{path}, Manual: []string{manualPath}}
	out := func(want bool, origins int) {
		t.Helper()
		n := discovery.Resolve(c, set)
		r := discoveryRoot(t, n, model.ClaudeCode, path)
		if !discovery.RowExists(n.Roots, model.ClaudeCode, row.IdentityKey) || r.IdentityKey != row.IdentityKey || r.EffectiveEnabled != want || len(r.Origins) != origins || !cfg.Enabled || !cfg.AutoDiscover {
			t.Fatalf("altered identity/global settings or discarded origins %+v / %+v", r, cfg)
		}
	}
	for range 2 {
		if err := discovery.SetRowEnabled(&cfg, paths, false); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(cfg.ExcludedAutoPaths, []string{path}) || cfg.AdditionalPaths[0].Enabled {
		t.Fatalf("disable lost exact exclusion/native settings %+v", cfg)
	}
	out(false, 2)
	if err := discovery.RemoveManualFromRow(&cfg, paths); err != nil {
		t.Fatal(err)
	}
	if len(cfg.AdditionalPaths) != 1 || cfg.AdditionalPaths[0].Path != other || !slices.Equal(cfg.ExcludedAutoPaths, []string{path}) {
		t.Fatalf("remove restored exclusion or touched unrelated row %+v", cfg)
	}
	out(false, 1)
	paths.Manual = nil
	if err := discovery.SetRowEnabled(&cfg, paths, true); err != nil {
		t.Fatal(err)
	}
	if len(cfg.ExcludedAutoPaths) != 0 || len(cfg.AdditionalPaths) != 1 || cfg.AdditionalPaths[0].Enabled {
		t.Fatalf("enable resurrected removed path or modified other row %+v", cfg)
	}
	out(true, 1)
}

func TestPortSourceRowRejectsUnknownPathsAndPureAutoRemoval(t *testing.T) {
	var cfg = settings.DefaultSourceConfig()
	if err := discovery.SetRowEnabled(&cfg, discovery.RowConfigPaths{Manual: []string{"not present"}}, false); err == nil || !strings.Contains(err.Error(), "没有可操作的配置项") {
		t.Fatalf("unmatched row accepted: %v", err)
	}
	if err := discovery.RemoveManualFromRow(&cfg, discovery.RowConfigPaths{Auto: []string{"known-only-as-auto"}}); err == nil || !strings.Contains(err.Error(), "没有可移除的手动目录") {
		t.Fatalf("pure automatic row was removable: %v", err)
	}
	if len(cfg.ExcludedAutoPaths) != 0 || len(cfg.AdditionalPaths) != 0 || !cfg.Enabled || !cfg.AutoDiscover || discovery.RowExists(nil, model.ClaudeCode, "not present") {
		t.Fatalf("rejected mutation changed settings: %+v", cfg)
	}
}
