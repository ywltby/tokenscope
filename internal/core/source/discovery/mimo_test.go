package discovery_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestMiMoDiscovery(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	def := filepath.Join(home, ".local", "share", "mimocode")
	dir := filepath.Join(home, "custom", "data")
	ctx := discovery.ContextForHome(home, discovery.StartupEnv{MiMoHome: filepath.Dir(dir), XDGDataHome: home, MiMoDB: "chosen.sqlite"})
	cfg := settings.Settings{}
	if row := discoveryRoot(t, discovery.Resolve(ctx, cfg), model.MiMo, filepath.Join(def, "mimocode.db")); row.SelectedForCollection() || !row.HiddenByDefaultMissing() {
		t.Fatal(row)
	}
	for _, base := range []string{dir, def} {
		if err := os.MkdirAll(base, 0700); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{"mimocode.db", "mimocode-nightly_1.db", "mimocode-.db", "mimocode-xx.db-wal", "other.db", "chosen.sqlite"} {
			if err := os.WriteFile(filepath.Join(base, file), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	v := settings.DefaultSourceConfig()
	v.AdditionalPaths = []settings.AdditionalSourcePath{{Path: dir, Enabled: true}, {Path: filepath.Join(dir, "other.db"), Enabled: true}}
	v.ExcludedAutoPaths = []string{filepath.Join(def, "mimocode-nightly_1.db")}
	cfg.Sources.MiMo = &v
	roots := discovery.Resolve(ctx, cfg)
	n := 0
	for _, r := range roots.Roots {
		if r.App == model.MiMo && r.SelectedForCollection() {
			n++
		}
	}
	if n != 5 || len(discoveryRoot(t, roots, model.MiMo, filepath.Join(dir, "mimocode.db")).Origins) != 2 {
		t.Fatal(roots)
	}
	for _, override := range []string{"../escape.db", ":memory:"} {
		ctx.Env.MiMoDB = override
		for _, r := range discovery.Resolve(ctx, cfg).Roots {
			if r.App == model.MiMo {
				for _, o := range r.Origins {
					if o.EnvVar == "MIMOCODE_DB" {
						t.Fatal(r)
					}
				}
			}
		}
	}
	v.Enabled = false
	ctx.Env.XDGDataHome = "" // This probe only covers disabled MiMo paths.
	ctx.Probe = func(p string) discovery.RootProbe {
		if filepath.Ext(p) == ".db" || filepath.Ext(p) == ".sqlite" {
			t.Fatalf("disabled probe %q", p)
		}
		return discovery.RootProbe{State: discovery.Missing}
	}
	ctx.DefaultRoots = map[model.AgentKind][]string{model.MiMo: {filepath.Join(def, "mimocode.db")}}
	for _, r := range discovery.Resolve(ctx, cfg).Roots {
		if r.App == model.MiMo && r.SelectedForCollection() {
			t.Fatal(r)
		}
	}
}

func TestMiMoIsolationAndOwnership(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "sources", "mimocode", "mimocode.db")
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx := discovery.ContextForAcceptance(root, discovery.StartupEnv{MiMoDB: filepath.Join(root, "other.db"), MiMoHome: root})
	ctx.DefaultRoots[model.ZCode] = []string{p}
	n := 0
	for _, r := range discovery.Resolve(ctx, settings.Settings{}).Roots {
		if r.App == model.MiMo || r.App == model.ZCode {
			if r.SelectedForCollection() || r.ConflictWith == "" || r.DisplayPath != p {
				t.Fatal(r)
			}
			n++
		}
	}
	if n != 2 {
		t.Fatal(n)
	}
}

func TestMiMoManualFileAndDirectoryUsePhysicalType(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	dir := filepath.Join(home, "custom.data")
	db := filepath.Join(dir, "mimocode.db")
	custom := filepath.Join(home, "no-extension")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{db, custom} {
		if err := os.WriteFile(p, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := discovery.ContextForHome(home, discovery.StartupEnv{})
	cfg := settings.DefaultSourceConfig()
	cfg.AutoDiscover = false
	cfg.AdditionalPaths = []settings.AdditionalSourcePath{{Path: dir, Enabled: true}, {Path: custom, Enabled: true}}
	roots := discovery.Resolve(ctx, settings.Settings{Sources: settings.AgentSources{MiMo: &cfg}})
	for _, p := range []string{db, custom} {
		if !discoveryRoot(t, roots, model.MiMo, p).SelectedForCollection() {
			t.Fatal(p)
		}
	}
}
