package integration_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortSettingsTransactionsPreserveLatestValuesAndConsent(t *testing.T) {
	t.Run("settings_transactions_preserve_unrelated_fields", func(t *testing.T) {
		path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
		portWrite(t, path, "price_auto_sync = true\n")
		portInterleaveSettings(t, path, func(s *settings.Settings) error { v := "minimize"; s.CloseAction = &v; return nil },
			func() error {
				return settings.Update(path, func(s *settings.Settings) error { s.PriceAutoSync = false; return nil })
			})
		got := portLoadSettings(t, path)
		if got.PriceAutoSync || got.CloseAction == nil || *got.CloseAction != "minimize" {
			t.Fatalf("updates lost: %+v", got)
		}
	})
	t.Run("ensure_toml_cannot_overwrite_concurrent_update", func(t *testing.T) {
		path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
		portInterleaveSettings(t, path, func(s *settings.Settings) error { s.PriceAutoSync = false; return nil }, func() error { return settings.EnsureTOML(path) })
		if body := portReadFile(t, path); !strings.Contains(body, "price_auto_sync = false") || portLoadSettings(t, path).PriceAutoSync {
			t.Fatalf("initializer overwrote the writer: %s", body)
		}
	})
	t.Run("failed_update_preserves_original_bytes", func(t *testing.T) {
		path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
		const valid = "price_auto_sync = false\n"
		portWrite(t, path, valid)
		failed := errors.New("rejected setting")
		if err := settings.Update(path, func(s *settings.Settings) error { s.PriceAutoSync = true; return failed }); !errors.Is(err, failed) ||
			portReadFile(t, path) != valid {
			t.Fatalf("failed callback rewrote original: %v", err)
		}
		const corrupt = "not [valid toml"
		portWrite(t, path, corrupt)
		if err := settings.Update(path, func(*settings.Settings) error { return nil }); err == nil || portReadFile(t, path) != corrupt {
			t.Fatalf("corrupt TOML was overwritten: %v", err)
		}
	})
	t.Run("ensure_toml_migration_keeps_values", func(t *testing.T) {
		root := testutil.RecycledTempDir(t)
		path, legacy := filepath.Join(root, "settings.toml"), filepath.Join(root, "settings.json")
		const body = `{"price_auto_sync": false}`
		portWrite(t, legacy, body)
		if err := settings.EnsureTOML(path); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(legacy); !errors.Is(err, fs.ErrNotExist) || portLoadSettings(t, path).PriceAutoSync || portReadFile(t, legacy+".bak") != body {
			t.Fatalf("initial migration lost a setting or original archival bytes: %v", err)
		}
		before := portReadFile(t, path)
		if err := settings.EnsureTOML(path); err != nil || portReadFile(t, path) != before {
			t.Fatalf("second ensure rewrote TOML: %v", err)
		}
	})
	t.Run("privacy_accept_preserves_existing_settings", func(t *testing.T) {
		root := testutil.RecycledTempDir(t)
		path := filepath.Join(root, "settings.toml")
		old := filepath.ToSlash(filepath.Join(root, "existing-logs"))
		portWrite(t, path, "price_auto_sync = false\nclose_action = \"minimize\"\n[sources.claude]\nenabled = false\ndir = \""+old+"\"\n")
		if err := settings.AcceptPrivacyPolicy(path); err != nil {
			t.Fatal(err)
		}
		got := portLoadSettings(t, path)
		cfg := got.SourceConfig(model.ClaudeCode)
		if got.PriceAutoSync || got.CloseAction == nil || *got.CloseAction != "minimize" || cfg.Enabled || !cfg.LegacyFormat ||
			cfg.Dir == nil || *cfg.Dir != old || !got.PrivacyPolicyAccepted || !got.UserAgreementAccepted {
			t.Fatalf("acceptance clobbered existing fields: %+v cfg=%+v", got, cfg)
		}
	})
	t.Run("privacy_accept_migrates_legacy_after_user_action", func(t *testing.T) {
		root := testutil.RecycledTempDir(t)
		path, legacy := filepath.Join(root, "settings.toml"), filepath.Join(root, "settings.json")
		const body = `{"price_auto_sync":false,"sources":{"claude":{"enabled":false}}}`
		portWrite(t, legacy, body)
		if granted, err := settings.ReadConsent(path); err != nil || granted != settings.ConsentMissing || portReadFile(t, legacy) != body {
			t.Fatalf("consent probe read/migrated legacy settings: %s %v", granted, err)
		}
		if err := settings.AcceptPrivacyPolicy(path); err != nil {
			t.Fatal(err)
		}
		got := portLoadSettings(t, path)
		state, err := settings.ReadConsent(path)
		if err != nil || state != settings.ConsentGranted || got.PriceAutoSync || got.SourceConfig(model.ClaudeCode).Enabled ||
			portReadFile(t, legacy+".bak") != body {
			t.Fatalf("acceptance did not migrate without loss: %+v %s %v", got, state, err)
		}
		if _, err := os.Stat(legacy); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("legacy not archived: %v", err)
		}
	})
	t.Run("privacy_accept_save_failure_keeps_gate_closed", func(t *testing.T) {
		root := testutil.RecycledTempDir(t)
		path := filepath.Join(root, "settings.toml")
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := settings.AcceptPrivacyPolicy(path); err == nil {
			t.Fatal("directory-occupied TOML target was accepted")
		}
		if granted, _ := settings.ReadConsent(path); granted == settings.ConsentGranted {
			t.Fatal("failed acceptance opened gate")
		}
		// Keep the ordinary synthetic directory in this same recycled root.
		if err := os.Rename(path, filepath.Join(root, "retained-directory")); err != nil {
			t.Fatal(err)
		}
		if err := settings.AcceptPrivacyPolicy(path); err != nil {
			t.Fatal(err)
		}
		if got, err := settings.ReadConsent(path); err != nil || got != settings.ConsentGranted {
			t.Fatalf("retry=%s %v", got, err)
		}
		bad := filepath.Join(root, "bad", "settings.toml")
		legacy := filepath.Join(filepath.Dir(bad), "settings.json")
		const broken = `{"price_auto_sync":false,"broken"`
		portWrite(t, legacy, broken)
		if err := settings.AcceptPrivacyPolicy(bad); err == nil || portReadFile(t, legacy) != broken {
			t.Fatalf("corrupt legacy overwritten: %v", err)
		}
		if _, err := os.Stat(bad); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("partial TOML left: %v", err)
		}
		if got, err := settings.ReadConsent(bad); err != nil || got != settings.ConsentMissing {
			t.Fatalf("corrupt legacy opened gate: %s %v", got, err)
		}
	})
	t.Run("privacy_concurrent_updates_preserve_acceptance", func(t *testing.T) {
		path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
		portWrite(t, path, "price_auto_sync = true\n")
		portInterleaveSettings(t, path, func(s *settings.Settings) error { v := "quit"; s.CloseAction = &v; return nil },
			func() error { return settings.AcceptPrivacyPolicy(path) })
		if err := settings.Update(path, func(s *settings.Settings) error { s.PriceAutoSync = false; return nil }); err != nil {
			t.Fatal(err)
		}
		got := portLoadSettings(t, path)
		if state, err := settings.ReadConsent(path); err != nil || state != settings.ConsentGranted ||
			got.CloseAction == nil || *got.CloseAction != "quit" || got.PriceAutoSync {
			t.Fatalf("concurrent/post-accept settings lost: %+v %s %v", got, state, err)
		}
	})
}

func portInterleaveSettings(t *testing.T, path string, change func(*settings.Settings) error, follower func() error) {
	t.Helper()
	entered, resume := make(chan struct{}), make(chan struct{})
	first, second := make(chan error, 1), make(chan error, 1)
	go func() {
		first <- settings.Update(path, func(s *settings.Settings) error {
			close(entered)
			<-resume
			return change(s)
		})
	}()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("leader did not enter: %v", err)
	}
	started := make(chan struct{})
	go func() {
		close(started)
		second <- follower()
	}()
	<-started
	close(resume)
	if err := errors.Join(<-first, <-second); err != nil {
		t.Fatal(err)
	}
}
func portLoadSettings(t *testing.T, path string) settings.Settings {
	t.Helper()
	s, err := settings.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func portReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
