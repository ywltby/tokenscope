package settings_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestConsentPreflightAndStrictStartup(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	current := settings.PrivacyPolicyRevision
	pair := fmt.Sprintf("privacy_policy_accepted = true\nuser_agreement_accepted = true\nprivacy_policy_revision = %d\nuser_agreement_revision = %d\n", current, current)
	for _, tc := range []struct {
		body  string
		state settings.ConsentState
	}{
		{pair, settings.ConsentGranted},
		{strings.Replace(pair, "privacy_policy_accepted", "Privacy_policy_accepted", 1), settings.ConsentNotGranted},
		{strings.Replace(pair, "true", "false", 1), settings.ConsentNotGranted},
		{strings.Replace(pair, "user_agreement_accepted = true", "user_agreement_accepted = false", 1), settings.ConsentStaleRevision},
		{strings.Replace(pair, "privacy_policy_revision", "other", 1), settings.ConsentStaleRevision},
		{strings.ReplaceAll(pair, fmt.Sprint(current), fmt.Sprint(current+1)), settings.ConsentStaleRevision},
		{pair + "user_agreement_accepted = true\n", settings.ConsentUnreadable},
		{strings.Replace(pair, "true", "1", 1), settings.ConsentUnreadable},
		{"[other]\n" + pair, settings.ConsentNotGranted},
	} {
		writeSettingsFixture(t, path, tc.body)
		got, err := settings.PeekConsent(path)
		if got.State != tc.state || (err != nil) != (tc.state == settings.ConsentUnreadable) {
			t.Fatalf("%q: got %+v %v", tc.body, got, err)
		}
	}
	writeSettingsFixture(t, path, pair+"timezone = 7\n")
	if got, err := settings.PeekConsent(path); err != nil || got.State != settings.ConsentGranted {
		t.Fatal(got, err)
	}
	if _, err := settings.LoadConsented(path); err == nil {
		t.Fatal("invalid timezone allowed startup")
	}
	writeSettingsFixture(t, path, strings.Replace(pair, "true", "false", 1))
	if _, err := settings.LoadConsented(path); !errors.Is(err, settings.ErrConsentChanged) {
		t.Fatalf("withdrawn: %v", err)
	}
}

func TestConsentForEmptyConfigAndMissingSnapshot(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	if _, err := settings.LoadConsented(path); !errors.Is(err, settings.ErrConsentChanged) {
		t.Fatal(err)
	}
	writeSettingsFixture(t, path, "# no preferences yet\n")
	check, err := settings.PeekConsent(path)
	if err != nil || check.State == settings.ConsentGranted {
		t.Fatal(check, err)
	}
	if err := settings.CommitConsent(path, check); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.LoadConsented(path); err != nil {
		t.Fatal(err)
	}
}

func TestConsentCommitPreservesOtherEditsAndRejectsWithdrawal(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "settings.toml")
	prior, err := settings.PeekConsent(path)
	if err != nil || prior.State != settings.ConsentMissing {
		t.Fatal(prior, err)
	}
	writeSettingsFixture(t, path, "privacy_policy_accepted=false\n")
	if err = settings.CommitConsent(path, prior); !errors.Is(err, settings.ErrConsentChanged) {
		t.Fatalf("superseded: %v", err)
	}
	prior, err = settings.PeekConsent(path)
	if err != nil {
		t.Fatal(err)
	}
	writeSettingsFixture(t, path, "privacy_policy_accepted=false\ntimezone='UTC'\nproxy_mode='system'\n[custom]\ncolor='green'\n[sources.codex]\nenabled=false\ndir='alt'\n")
	if err = settings.CommitConsent(path, prior); err != nil {
		t.Fatal(err)
	}
	cfg, err := settings.LoadConsented(path)
	if err != nil || cfg.Timezone == nil || *cfg.Timezone != "UTC" || cfg.Sources.Codex == nil || cfg.Sources.Codex.Enabled {
		t.Fatal(cfg, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "green") || !strings.Contains(string(data), "alt") || !strings.Contains(string(data), "proxy_mode") {
		t.Fatal(string(data), err)
	}
	if err = settings.CommitConsent(path, prior); !errors.Is(err, settings.ErrConsentChanged) {
		t.Fatal("replayed decision", err)
	}
}

func TestConsentMissingNeverUsesLegacyUntilApproved(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "settings.toml")
	writeSettingsFixture(t, filepath.Join(root, "settings.json"), `{"timezone":"UTC","privacy_policy_accepted":true,"user_agreement_accepted":true,"privacy_policy_revision":13,"user_agreement_revision":13}`)
	prior, err := settings.PeekConsent(path)
	if err != nil || prior.State != settings.ConsentMissing {
		t.Fatal(prior, err)
	}
	if _, err := settings.LoadConsented(path); !errors.Is(err, settings.ErrConsentChanged) {
		t.Fatal(err)
	}
	if err = settings.CommitConsent(path, prior); err != nil {
		t.Fatal(err)
	}
	if s, err := settings.LoadConsented(path); err != nil || s.Timezone == nil || *s.Timezone != "UTC" {
		t.Fatal(s, err)
	}
}
