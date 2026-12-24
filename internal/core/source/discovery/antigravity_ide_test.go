package discovery_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestLegacyIDEIsNotProbedUntilEnabled(t *testing.T) {
	home := filepath.Join(testutil.RecycledTempDir(t), "home")
	defaults := discovery.ContextForHome(home, discovery.StartupEnv{})
	target := filepath.Join(home, ".gemini", "antigravity")
	probes := 0
	ctx := discovery.Context{
		Home: home, DataDir: filepath.Join(home, "data"), DefaultRoots: defaults.DefaultRoots,
		ClaudeMapping: defaults.ClaudeMapping,
		Probe: func(path string) discovery.RootProbe {
			if strings.EqualFold(filepath.Clean(path), target) {
				probes++
				return readyProbe(target)
			}
			return discovery.RootProbe{State: discovery.Missing}
		},
	}
	disabled := discovery.Resolve(ctx, settings.Default())
	for _, row := range disabled.Roots {
		if row.App == model.AntigravityIDE {
			t.Fatalf("disabled legacy IDE has a resolved root: %+v", row)
		}
	}
	if probes != 0 {
		t.Fatalf("disabled legacy IDE probed its source root %d times", probes)
	}

	cfg := settings.Default()
	ide := settings.DefaultSourceConfigFor(model.AntigravityIDE)
	ide.Enabled = true
	cfg.Sources.AntigravityIDE = &ide
	enabled := discovery.Resolve(ctx, cfg)
	var rows []discovery.ResolvedRoot
	for _, row := range enabled.Roots {
		if row.App == model.AntigravityIDE {
			rows = append(rows, row)
		}
	}
	if probes == 0 || len(rows) != 1 || !rows[0].SelectedForCollection() || !rows[0].IdentityConfirmed {
		t.Fatalf("enabled legacy IDE probes=%d rows=%+v", probes, rows)
	}
}
