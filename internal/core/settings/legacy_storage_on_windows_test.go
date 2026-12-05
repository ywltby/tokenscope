//go:build windows && acceptance

package settings

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func writeLegacyProfileAt(t *testing.T, path, theme, zone, rollups string) {
	t.Helper()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	files := legacyTestProfile()
	const prefix = "_http://tauri.localhost\x00\x01"
	var wal legacyTestLog
	wal.add(legacyTestBatch(200,
		legacyTestDatum{key: prefix + "tokenscope-theme", value: "\x01" + theme},
		legacyTestDatum{key: prefix + "tokenscope-tz", value: "\x01" + zone},
		legacyTestDatum{key: prefix + "tokenscope-view-filters", value: "\x01" + `{"by":"day","agent":"all","rollupsMode":"` + rollups + `"}`},
	))
	files["000012.log"] = wal.bytes
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(path, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAcceptanceLegacyProfileUsesOnlyIsolatedWebView(t *testing.T) {
	for _, scenario := range []string{"both", "missing", "junction"} {
		t.Run(scenario, func(t *testing.T) {
			parent := testutil.RecycledTempDir(t)
			host := filepath.Join(parent, "host")
			isolated := filepath.Join(parent, "root")
			if err := os.MkdirAll(isolated, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOCALAPPDATA", host)
			hostWebview := filepath.Join(host, "io.github.ywltby.tokenscope")
			hostDB := levelDBPath(hostWebview)
			writeLegacyProfileAt(t, hostDB, "dark", "UTC", "detail_only")
			hostBefore := fingerprintLegacyTestProfile(t, hostDB)

			cfg, err := acceptance.ValidateAcceptanceEnv(isolated, "", acceptance.BeforeSpawn)
			if err != nil {
				t.Fatal(err)
			}
			webview := filepath.Join(isolated, "webview")
			if scenario == "both" {
				writeLegacyProfileAt(t, levelDBPath(webview), "light", "Asia/Tokyo", "auto")
			}
			if scenario == "junction" {
				cmd := exec.Command("cmd.exe", "/D", "/C", "mklink", "/J", webview, hostWebview)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("create owned synthetic junction: %v: %s", err, out)
				}
			}
			dest := filepath.Join(isolated, "settings.toml")
			before := writePreferenceConsentFixture(t, dest, PrivacyPolicyRevision, "")
			applied, err := MigrateLegacyWebViewPrefs(dest, &cfg)
			if scenario == "junction" {
				if applied || err == nil {
					t.Fatalf("should refuse linked webview: %v %v", applied, err)
				}
				data, readErr := os.ReadFile(dest)
				if readErr != nil || string(data) != before {
					t.Fatalf("rejected migration wrote TOML: %s %v", data, readErr)
				}
			} else {
				if !applied || err != nil {
					t.Fatalf("expected migration to finish: %v %v", applied, err)
				}
				s, err := Load(dest)
				if err != nil || s.UI == nil || !s.UI.LegacyUIPrefsMigrated {
					t.Fatalf("unreadable migration result: %+v %v", s, err)
				}
				if scenario == "both" {
					if s.Timezone == nil || *s.Timezone != "Asia/Tokyo" || s.UI.Theme == nil ||
						*s.UI.Theme != "light" || s.UI.ViewFilters == nil || s.UI.ViewFilters.RollupsMode != "auto" {
						t.Fatalf("host preferences leaked into acceptance: %+v %v", s, s.UI)
					}
				} else if s.UI.Theme != nil || s.Timezone != nil || s.UI.ViewFilters != nil {
					t.Fatalf("absent isolated profile fell back to host: %+v %v", s, s.UI)
				}
			}
			assertLegacyTestProfileUnchanged(t, hostDB, hostBefore)
		})
	}
}
