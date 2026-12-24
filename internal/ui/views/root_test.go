package views

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func click(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	for _, role := range []ui.Role{ui.RoleButton, ui.RolePopUpButton, ui.RoleRadio, ui.RoleCheckBox} {
		if n, ok := tt.AccessByRole(role, label); ok && n.Bounds.H > 0 && n.Bounds.W > 0 {
			tt.ClickAt(n.Bounds.X+n.Bounds.W/2, n.Bounds.Y+n.Bounds.H/2)
			return
		}
	}
	if err := tt.Click(label); err != nil {
		t.Fatal(err)
	}
}

func present(t *testing.T, tt *ui.Tester, label string) ui.Rect {
	t.Helper()
	if r, ok := tt.Find(label); ok {
		return r
	}
	t.Fatalf("missing %q; visible text: %v", label, tt.Texts())
	return ui.Rect{}
}

func absent(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	if _, ok := tt.Find(label); ok {
		t.Fatalf("unexpected %q", label)
	}
}

func eventuallyFrame(t *testing.T, tt *ui.Tester, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if ok() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("view did not reach expected state; visible text: %v", tt.Texts())
}

func TestRootPrivacyRequiresCurrentConsentBeforeBusiness(t *testing.T) {
	type fixture struct{ name, raw string }
	inputs := []fixture{
		{"missing", ""}, {"denied", "privacy_policy_accepted = false\n"},
		{"corrupt", "[broken\n"},
	}
	for r := 1; r < int(settings.PrivacyPolicyRevision); r++ {
		inputs = append(inputs, fixture{fmt.Sprintf("revision%d", r), oldConsent(r) + "\n[ui]\ntheme='light'\n"})
	}
	for _, input := range inputs {
		t.Run(input.name, func(t *testing.T) {
			dir := testutil.RecycledTempDir(t)
			path := filepath.Join(dir, "settings.toml")
			if input.raw != "" {
				if err := os.WriteFile(path, []byte(input.raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var calls atomic.Int32
			g := privacy.NewGate(privacy.Options[Business]{SettingsPath: path, Initialize: func(context.Context) (*Business, error) {
				calls.Add(1)
				return &Business{}, nil
			}})
			g.Bootstrap(t.Context())
			quit := 0
			v := NewRoot(RootOptions{Gate: g, Context: t.Context(), OnQuit: func() { quit++ }, OnTheme: func(string) bool {
				t.Fatal("unaccepted settings attempted to override system appearance")
				return false
			}})
			tt := ui.NewTesterWith(v.Render, 980, 620, interactionTesterOptions(true))
			tt.SetLocale("en")
			present(t, tt, "Privacy Policy")
			want := fmt.Sprintf("Read and accept both revision %d legal documents to continue.", settings.PrivacyPolicyRevision)
			if _, ok := tt.Find(want); !ok {
				t.Errorf("missing current English consent notice %q", want)
			}
			present(t, tt, "The Simplified Chinese legal text is authoritative.")
			absent(t, tt, "Usage summary")
			absent(t, tt, "Settings")
			click(t, tt, "License Agreement")
			present(t, tt, "License Agreement")
			click(t, tt, "Decline and exit")
			present(t, tt, "Exit TokenScope?")
			click(t, tt, "Cancel")
			absent(t, tt, "Exit TokenScope?")
			click(t, tt, "Decline and exit")
			click(t, tt, "Exit")
			if quit != 1 || calls.Load() != 0 {
				t.Fatalf("quit=%d initialize=%d", quit, calls.Load())
			}
			got, err := os.ReadFile(path)
			if (input.raw == "" && !os.IsNotExist(err)) || string(got) != input.raw {
				t.Fatalf("consent was changed: %q %v", got, err)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) > 1 {
				t.Fatalf("business side effects: %v %v", entries, err)
			}
		})
	}
}

func oldConsent(revision int) string {
	return fmt.Sprintf("privacy_policy_accepted = true\nprivacy_policy_revision = %d\nuser_agreement_accepted = true\nuser_agreement_revision = %d\n", revision, revision)
}

func TestRootCurrentConsentSkipsPromptWhileStarting(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	if err := settings.AcceptPrivacyPolicy(path); err != nil {
		t.Fatal(err)
	}
	paused, resume := context.WithCancel(t.Context())
	defer resume()
	g := privacy.NewGate(privacy.Options[Business]{SettingsPath: path, Initialize: func(context.Context) (*Business, error) {
		<-paused.Done()
		return &Business{}, nil
	}})
	v := NewRoot(RootOptions{Gate: g, Context: t.Context()})
	tt := newViewTester(v.Render, 1280, 820)
	tt.SetLocale("en")
	v.StartBootstrap()
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("Starting the main view…"); return ok })
	absent(t, tt, "Privacy Policy")
	absent(t, tt, "Accept and continue")
	absent(t, tt, "Decline and exit")
	absent(t, tt, "Usage summary")

	// The runtime may become ready while the pre-start exit dialog is open.
	v.ShowClosePrompt()
	tt.Frame()
	present(t, tt, "Exit TokenScope?")
	resume()
	eventuallyFrame(t, tt, func() bool { return g.Snapshot().Phase == privacy.Ready })
	tt.Frame()
	present(t, tt, "Exit TokenScope?")
	absent(t, tt, "Privacy Policy")
	absent(t, tt, "Usage summary")
	click(t, tt, "Cancel")
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("Usage summary"); return ok })
	absent(t, tt, "Accept and continue")
}

func TestRootStartupFailureRetriesWithoutRepeatingConsent(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	if err := settings.AcceptPrivacyPolicy(path); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	g := privacy.NewGate(privacy.Options[Business]{SettingsPath: path, Initialize: func(context.Context) (*Business, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("startup failed")
		}
		return &Business{}, nil
	}})
	if s, err := g.Bootstrap(t.Context()); err == nil || s.Phase != privacy.BlockedError {
		t.Fatalf("expected startup failure, got %+v %v", s, err)
	}
	v := NewRoot(RootOptions{Gate: g, Context: t.Context()})
	tt := newViewTester(v.Render, 980, 620)
	tt.SetLocale("en")
	present(t, tt, "Could not check privacy settings or start the main view.")
	absent(t, tt, "Accept and continue")
	absent(t, tt, "Usage summary")
	click(t, tt, "Check again")
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("Usage summary"); return ok })
}

func TestRootAcceptanceAndCanvasFollowAppearance(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	var count atomic.Int32
	g := privacy.NewGate(privacy.Options[Business]{SettingsPath: path, Initialize: func(context.Context) (*Business, error) {
		count.Add(1)
		return &Business{}, nil
	}})
	g.Bootstrap(t.Context())
	v := NewRoot(RootOptions{Gate: g, Context: t.Context()})
	tt := ui.NewTesterWith(v.Render, 1280, 820, interactionTesterOptions(true))
	tt.SetLocale("zh-Hans")
	present(t, tt, "隐私政策")
	want := fmt.Sprintf("请阅读并同意两份修订 %d 法律文档后继续。", settings.PrivacyPolicyRevision)
	if _, ok := tt.Find(want); !ok {
		t.Errorf("缺少当前修订的同意提示 %q", want)
	}
	click(t, tt, "同意并继续")
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("用量汇总"); return ok })
	absent(t, tt, "同意并继续")
	for _, dark := range []bool{true, false} {
		tt.SetDark(dark)
		got := tt.Image().RGBAAt(2, 815)
		p := theme.Palette(dark).Canvas
		if got.R != p.R || got.G != p.G || got.B != p.B {
			t.Errorf("dark=%v canvas=%v want %v", dark, got, p)
		}
	}
	if count.Load() != 1 {
		t.Fatalf("initialize=%d", count.Load())
	}
}

func TestRootUsesResolvedSystemThemeOnTheSourceChangeFrame(t *testing.T) {
	mode := "system"
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	if err := settings.Update(path, func(s *settings.Settings) error {
		s.UI = &settings.UISettings{Theme: &mode}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctl := controller.NewSettingsController(controller.SettingsDeps{
		Load: func() (settings.Settings, error) { return settings.Load(path) },
		Save: func(fn func(*settings.Settings) error) error { return settings.Update(path, fn) },
	})
	<-ctl.Refresh()
	v := readyRoot(t, &Business{Settings: ctl})
	v.opt.OnTheme = func(source string) bool {
		if source != mode {
			t.Fatalf("applied theme source %q, want %q", source, mode)
		}
		// The backend's resolved system mode is dark even though the
		// context was created with the prior light override.
		return true
	}
	tt := newViewTester(v.Render, 980, 620)
	pixel := tt.Image().RGBAAt(3, 616)
	want := theme.Palette(true).Canvas
	if pixel.R != want.R || pixel.G != want.G || pixel.B != want.B {
		t.Fatalf("change frame painted stale appearance: %v, want %v", pixel, want)
	}
}
