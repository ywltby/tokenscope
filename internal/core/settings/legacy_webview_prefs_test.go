package settings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func writePreferenceConsentFixture(t *testing.T, path string, revision uint8, extra string) string {
	t.Helper()
	body := fmt.Sprintf("privacy_policy_accepted = true\nprivacy_policy_revision = %d\nuser_agreement_accepted = true\nuser_agreement_revision = %d\n%s", revision, revision, extra)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestLegacyPreferencesReadAfterCurrentPairedConsentOnlyAndOnce(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "settings.toml")
	old := writePreferenceConsentFixture(t, path, 7, "timezone = ''\n")
	sourceCalls, reads := 0, 0
	source := func() (string, error) {
		sourceCalls++
		return filepath.Join(root, "webview"), nil
	}
	read := func(dir string) (map[string]string, error) {
		reads++
		if dir != filepath.Join(root, "webview") {
			t.Fatalf("unexpected source %s", dir)
		}
		return map[string]string{
			"tokenscope-theme":        "dark",
			"tokenscope-token-colors": `{"input":"#11aaff","cache_read":"#ffffff","invalid":"#222222","output":"red"}`,
			"tokenscope-view-filters": `{"by":"project","agent":"codex","preset":{"kind":"rolling","hours":"24"},"rollupsMode":"detail_only","drill":{"type":"model","key":"key","label":"模型"},"modelKeyVersion":1}`,
			"tokenscope-tz":           "UTC",
		}, nil
	}
	if applied, err := migrateLegacyPrefs(path, source, read); err != nil || applied || sourceCalls != 0 || reads != 0 {
		t.Fatalf("stale consent reached old profile: applied=%t source=%d reads=%d %v", applied, sourceCalls, reads, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != old {
		t.Fatalf("stale settings changed: %s %v", got, err)
	}
	if err := AcceptPrivacyPolicy(path); err != nil {
		t.Fatal(err)
	}
	if applied, err := migrateLegacyPrefs(path, source, read); err != nil || !applied || sourceCalls != 1 || reads != 1 {
		t.Fatalf("current consent did not migrate once: applied=%t source=%d reads=%d %v", applied, sourceCalls, reads, err)
	}
	s, err := Load(path)
	if err != nil || s.UI == nil || !s.UI.LegacyUIPrefsMigrated || s.UI.Theme == nil || *s.UI.Theme != "dark" {
		t.Fatalf("wrong state after migration: %+v %v", s, err)
	}
	if s.Timezone == nil || *s.Timezone != "UTC" ||
		len(s.UI.TokenColors) != 2 || s.UI.TokenColors["input"] != "#11AAFF" || s.UI.TokenColors["cache_read"] != "#FFFFFF" {
		t.Fatalf("timezone or colors not migrated: %+v", s)
	}
	v := s.UI.ViewFilters
	if v == nil || v.By != "project" || v.Agent != "codex" || v.RollupsMode != "detail_only" ||
		v.Preset == nil || v.Preset.Kind != "rolling" || v.Preset.Hours != 24 ||
		v.Drill == nil || v.Drill.Type != "model" || v.Drill.Key != "key" || v.Drill.Label != "模型" ||
		v.ModelKeyVersion == nil || *v.ModelKeyVersion != 1 {
		t.Fatalf("view preferences lost: %+v", v)
	}
	persisted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	beforeUI, ui, found := strings.Cut(string(persisted), "[ui]")
	if !found || strings.Contains(beforeUI, "legacy_ui_prefs_migrated") ||
		!strings.Contains(ui, "legacy_ui_prefs_migrated = true") {
		t.Fatalf("migration flag outside [ui]: %s", persisted)
	}
	if applied, err := migrateLegacyPrefs(path, source, read); err != nil || applied || sourceCalls != 1 || reads != 1 {
		t.Fatalf("completed migration repeated: applied=%t source=%d reads=%d %v", applied, sourceCalls, reads, err)
	}
}

func TestLegacyPreferencesTimezoneAndRetryWithoutWrite(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for i, tc := range []struct{ toml, want string }{
		{"", "UTC"}, {"timezone = ''", "UTC"}, {"timezone = \"  \\t  \"", "UTC"},
		{"timezone = \"\\uFEFF\"", "UTC"}, {"timezone = 'Asia/Tokyo'", "Asia/Tokyo"},
		{"timezone = 'Not/AZone'", "Not/AZone"},
	} {
		path := filepath.Join(root, fmt.Sprintf("case-%d.toml", i))
		before := writePreferenceConsentFixture(t, path, PrivacyPolicyRevision, tc.toml+"\n")
		fault := errors.New("simulated locked manifest")
		source := func() (string, error) { return filepath.Join(root, "synthetic"), nil }
		if applied, err := migrateLegacyPrefs(path, source, func(string) (map[string]string, error) {
			return nil, fault
		}); applied || !errors.Is(err, fault) {
			t.Fatalf("corrupt legacy data was marked complete: %t %v", applied, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != before {
			t.Fatalf("temporary migration failure changed TOML: %q %v", data, err)
		}
		if applied, err := migrateLegacyPrefs(path, source, func(string) (map[string]string, error) {
			return map[string]string{"tokenscope-tz": "UTC"}, nil
		}); !applied || err != nil {
			t.Fatalf("migration not retryable for %q: %t %v", tc.toml, applied, err)
		}
		s, err := Load(path)
		if err != nil || s.Timezone == nil || *s.Timezone != tc.want {
			t.Fatalf("timezone precedence for %q: %+v %v", tc.toml, s.Timezone, err)
		}
	}
}
