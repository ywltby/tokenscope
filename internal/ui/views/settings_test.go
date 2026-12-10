package views

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func readyRoot(t *testing.T, b *Business) *RootView {
	t.Helper()
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	g := privacy.NewGate(privacy.Options[Business]{SettingsPath: path, Initialize: func(context.Context) (*Business, error) { return b, nil }})
	if _, err := g.Accept(t.Context()); err != nil {
		t.Fatal(err)
	}
	return NewRoot(RootOptions{Context: t.Context(), Gate: g, Version: func() string { return "v-fixture.7" }})
}

func TestSettingsSourceResetCancellationAndPersistence(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	if err := settings.Update(path, func(s *settings.Settings) error {
		s.Sources.Codex = &settings.SourceConfig{Enabled: false, AutoDiscover: false}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := controller.NewSettingsController(controller.SettingsDeps{
		Load:        func() (settings.Settings, error) { return settings.Load(path) },
		Save:        func(fn func(*settings.Settings) error) error { return settings.Update(path, fn) },
		ResetSource: func(agent model.AgentKind) error { return settings.ResetSourceToDefault(path, agent) },
	})
	<-c.Refresh()
	tt := newViewTester(readyRoot(t, &Business{Settings: c}).Render, 980, 620)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	click(t, tt, "Data sources")
	name := present(t, tt, "Automatic read interval")
	for _, app := range []string{"Claude Code", "Codex", "WorkBuddy", "WorkBuddy AI", "Antigravity CLI", "CodeBuddy CLI"} {
		n, ok := tt.AccessByRole(ui.RoleSwitch, app)
		if !ok || n.Bounds.Y <= name.Y {
			t.Fatalf("source switch %q: %+v", app, n)
		}
	}
	absent(t, tt, "Auto-discover")
	absent(t, tt, "Add path")
	click(t, tt, "Reset to default")
	click(t, tt, "Cancel")
	got, _ := settings.Load(path)
	if got.SourceConfig(model.Codex).AutoDiscover {
		t.Fatal("cancel wrote settings")
	}
	click(t, tt, "Reset to default")
	click(t, tt, "Confirm reset")
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("Reset to default"); return !ok })
	got, _ = settings.Load(path)
	cfg := got.SourceConfig(model.Codex)
	if !cfg.AutoDiscover || cfg.Enabled {
		t.Fatalf("reset changed total switch or left old config: %+v", cfg)
	}
}

func TestSettingsSourceErrorIsRowScoped(t *testing.T) {
	c := controller.NewSettingsController(controller.SettingsDeps{
		Load: func() (settings.Settings, error) { return settings.Default(), nil },
		Save: func(func(*settings.Settings) error) error { return errors.New("synthetic write failure") },
	})
	<-c.Refresh()
	tt := newViewTester(readyRoot(t, &Business{Settings: c}).Render, 1280, 820)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	click(t, tt, "Data sources")
	target, ok := tt.AccessByRole(ui.RoleSwitch, "Codex")
	if !ok {
		t.Fatal("Codex switch not found")
	}
	tt.ClickAt(target.Bounds.X+target.Bounds.W/2, target.Bounds.Y+target.Bounds.H/2)
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("synthetic write failure"); return ok })
	work, _ := tt.AccessByRole(ui.RoleSwitch, "WorkBuddy")
	alerts := 0
	for _, n := range tt.AccessAll() {
		if n.Role == ui.RoleAlert && n.Name == "synthetic write failure" {
			alerts++
			if n.Bounds.Y < target.Bounds.Y || n.Bounds.Y >= work.Bounds.Y {
				t.Fatalf("error appears outside the Codex row: %+v", n)
			}
		}
	}
	if alerts != 1 {
		t.Fatalf("write error rendered %d times", alerts)
	}
	if s := c.Snapshot().Sources[model.Codex]; !s.Enabled.Value || s.Enabled.Err == nil {
		t.Fatalf("switch did not roll back: %+v", s)
	}
}

func TestSettingsPriceReadsOnEntryAndDoesNotBlockNavigation(t *testing.T) {
	called, release := make(chan struct{}, 2), make(chan struct{})
	defer close(release)
	aux := NewAuxiliary(AuxiliaryOptions{Context: t.Context(), ReadPriceTable: func(ctx context.Context) (report.PricingView, error) {
		called <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return report.PricingView{}, nil
	}})
	tt := newViewTester(readyRoot(t, &Business{Auxiliary: aux}).Render, 1280, 820)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	select {
	case <-called:
		t.Fatal("price table loaded before entry")
	default:
	}
	click(t, tt, "Pricing")
	<-called
	click(t, tt, "About")
	present(t, tt, "v-fixture.7")
}
