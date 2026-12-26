package discovery_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestOpenCodeDiscovery(t *testing.T) {
	home := testutil.RecycledTempDir(t)
	data := filepath.Join(home, "xdg")
	root := filepath.Join(data, "opencode")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"opencode.db", "opencode-next.db", "opencode-.db", "opencode-early.db-wal", "mimocode.db", "more.sqlite"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := discovery.ContextForHome(home, discovery.StartupEnv{XDGDataHome: data, OpenCodeDB: "more.sqlite"})
	v := settings.DefaultSourceConfig()
	v.AdditionalPaths = []settings.AdditionalSourcePath{{Path: root, Enabled: true}}
	cfg := settings.Settings{Sources: settings.AgentSources{OpenCode: &v}}
	count := func(want int) {
		t.Helper()
		n := 0
		for _, row := range discovery.Resolve(ctx, cfg).Roots {
			if row.App != model.OpenCode || !row.SelectedForCollection() {
				continue
			}
			switch filepath.Base(row.DisplayPath) {
			case "opencode.db", "opencode-next.db", "more.sqlite":
				n++
			default:
				t.Fatal(row.DisplayPath)
			}
		}
		if n != want {
			t.Fatalf("got %d active paths, want %d", n, want)
		}
	}
	count(3)
	for _, p := range []string{":memory:", "../more.sqlite"} {
		ctx.Env.OpenCodeDB = p
		count(2)
	}
	if ignored := discovery.Resolve(ctx, cfg).OpenCodeIgnoredEnv; len(ignored) != 1 || ignored[0] != "OPENCODE_DB" {
		t.Fatalf("unsafe override: %v", ignored)
	}
	ctx.Env.OpenCodeDB = filepath.Join(root, "more.sqlite")
	count(3)
	v.Enabled = false
	ctx.Probe = func(p string) discovery.RootProbe {
		if strings.Contains(p, "opencode") {
			t.Fatalf("disabled probe %q", p)
		}
		return discovery.RootProbe{State: discovery.Missing}
	}
	count(0)
}
