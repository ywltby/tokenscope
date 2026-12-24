package settings_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestLegacyAntigravityIDEIsOptInAndResetPreservesSwitch(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "settings.toml")
	if got := settings.Default().SourceConfig(model.AntigravityIDE); got.Enabled || !got.AutoDiscover {
		t.Fatalf("legacy IDE default=%+v", got)
	}
	if got := settings.Default().SourceConfig(model.AntigravityCLI); !got.Enabled {
		t.Fatal("the legacy IDE default leaked into the CLI switch")
	}
	// A TOML without the new section must never opt in implicitly.
	if err := settings.EnsureTOML(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = raw
	if got, err := settings.Load(path); err != nil || got.SourceConfig(model.AntigravityIDE).Enabled {
		t.Fatalf("missing IDE section default=%+v err=%v", got, err)
	}
	if err := settings.Update(path, func(s *settings.Settings) error {
		cfg := s.SourceConfig(model.AntigravityIDE)
		cfg.Enabled = true
		s.Sources.AntigravityIDE = &cfg
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := settings.Load(path); err != nil || !got.SourceConfig(model.AntigravityIDE).Enabled {
		t.Fatalf("enabled IDE section=%+v err=%v", got, err)
	}
	if err := settings.ResetSourceToDefault(path, model.AntigravityIDE); err != nil {
		t.Fatal(err)
	}
	if got, err := settings.Load(path); err != nil {
		t.Fatalf("load after reset: %+v / %v", got, err)
	} else {
		cfg := got.SourceConfig(model.AntigravityIDE)
		if !cfg.Enabled || !cfg.AutoDiscover || cfg.Dir != nil {
			t.Fatalf("reset replaced the IDE switch or defaults: %+v", cfg)
		}
	}
	if err := settings.Update(path, func(s *settings.Settings) error {
		cfg := s.SourceConfig(model.AntigravityIDE)
		cfg.Enabled = false
		s.Sources.AntigravityIDE = &cfg
		manual := filepath.Join(root, "manual")
		cfg.AdditionalPaths = []settings.AdditionalSourcePath{{Path: manual, Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := settings.ResetSourceToDefault(path, model.AntigravityIDE); err != nil {
		t.Fatal(err)
	}
	got, err := settings.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := got.SourceConfig(model.AntigravityIDE)
	if cfg.Enabled || !cfg.AutoDiscover || len(cfg.AdditionalPaths) != 0 || cfg.Dir != nil {
		t.Fatalf("disabled reset did not clear manual rows: %+v", cfg)
	}
}
