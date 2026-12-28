package settings_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func writeSettingsFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRevisionFourteenRequiresPairedConsentFromTOML(t *testing.T) {
	if settings.SettingsFormatRevision != 9 || settings.PrivacyPolicyRevision != 14 {
		t.Fatal("persistent configuration format or agreement revision changed")
	}
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "settings.toml")
	writeSettingsFixture(t, filepath.Join(root, "settings.json"),
		`{"privacy_policy_accepted":true,"privacy_policy_revision":14,"user_agreement_accepted":true,"user_agreement_revision":14}`)
	if got, err := settings.ReadConsent(path); err != nil || got != settings.ConsentMissing {
		t.Fatalf("legacy JSON granted authorization: %s %v", got, err)
	}
	for _, revision := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 15} {
		writeSettingsFixture(t, path, fmt.Sprintf("privacy_policy_accepted = true\nprivacy_policy_revision = %d\nuser_agreement_accepted = true\nuser_agreement_revision = %d\n", revision, revision))
		if got, err := settings.ReadConsent(path); err != nil || got != settings.ConsentStaleRevision {
			t.Fatalf("rev %d: %s %v", revision, got, err)
		}
	}
	for _, pair := range [][2]int{{11, 12}, {12, 11}, {12, 13}, {13, 12}, {13, 14}, {14, 13}} {
		writeSettingsFixture(t, path, fmt.Sprintf("privacy_policy_accepted = true\nprivacy_policy_revision = %d\nuser_agreement_accepted = true\nuser_agreement_revision = %d\n", pair[0], pair[1]))
		if got, err := settings.ReadConsent(path); err != nil || got != settings.ConsentStaleRevision {
			t.Fatalf("mixed consent %v: %s %v", pair, got, err)
		}
	}
	writeSettingsFixture(t, path, "privacy_policy_accepted = true\nprivacy_policy_revision = 14\nuser_agreement_accepted = false\nuser_agreement_revision = 14\n")
	if got, err := settings.ReadConsent(path); err != nil || got != settings.ConsentStaleRevision {
		t.Fatalf("consent without terms: %s %v", got, err)
	}
	writeSettingsFixture(t, path, "privacy_policy_accepted = false\nprivacy_policy_revision = 14\n")
	if got, err := settings.ReadConsent(path); err != nil || got != settings.ConsentNotGranted {
		t.Fatalf("declined consent: %s %v", got, err)
	}
	writeSettingsFixture(t, path, "privacy_policy_accepted = true\nprivacy_policy_revision = 14\nuser_agreement_accepted = true\nuser_agreement_revision = 14\ntimezone='UTC'\n")
	if got, err := settings.ReadConsent(path); err != nil || got != settings.ConsentGranted {
		t.Fatalf("paired consent missing: %s %v", got, err)
	}
	bad := "timezone=7\nprivacy_policy_accepted = true\nprivacy_policy_revision = 14\nuser_agreement_accepted = true\nuser_agreement_revision = 14\n"
	writeSettingsFixture(t, path, bad)
	if got, err := settings.ReadConsent(path); err == nil || got != settings.ConsentUnreadable {
		t.Fatalf("malformed TOML granted authorization: %s %v", got, err)
	}
	if err := settings.AcceptPrivacyPolicy(path); err == nil {
		t.Fatal("saved consent over malformed TOML")
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != bad {
		t.Fatalf("malformed settings overwritten: %s %v", after, err)
	}
}

func TestConcurrentSettingsReadsSeeOnlyCompleteReplacements(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	writeSettingsFixture(t, path, "collect_interval_secs = 5\ntimezone = 'UTC'\n")
	if err := settings.AcceptPrivacyPolicy(path); err != nil {
		t.Fatal(err)
	}

	// Keep a reader active during replacements. Both the scheduler and the
	// consent check must observe complete settings throughout.
	start := make(chan struct{})
	var readers sync.WaitGroup
	for range 2 {
		readers.Go(func() {
			<-start
			for range 128 {
				s, err := settings.Load(path)
				if err != nil || s.CollectIntervalSecs == nil || *s.CollectIntervalSecs != 5 ||
					s.Timezone == nil || (*s.Timezone != "UTC" && *s.Timezone != "Asia/Shanghai") {
					t.Errorf("incomplete settings: %+v, %v", s, err)
					return
				}
				if state, err := settings.ReadConsent(path); state != settings.ConsentGranted || err != nil {
					t.Errorf("consent changed: %s, %v", state, err)
					return
				}
			}
		})
	}
	close(start)
	for i := range 24 {
		if err := settings.Update(path, func(s *settings.Settings) error {
			zone := []string{"UTC", "Asia/Shanghai"}[i%2]
			s.Timezone = &zone
			return nil
		}); err != nil {
			t.Error(err)
			break
		}
	}
	readers.Wait()
	s, err := settings.Load(path)
	if err != nil || s.Timezone == nil || *s.Timezone != "Asia/Shanghai" {
		t.Fatalf("lost final time zone: %+v, %v", s, err)
	}
}

func TestUpdateUsesLatestValuesAndDoesNotPartiallyCommit(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	writeSettingsFixture(t, path, "timezone = 'Asia/Tokyo'\n[sources.codex]\nenabled = false\n[sources.claude]\nadditional_paths=[]\n")
	const writers = 24
	var group sync.WaitGroup
	results := make(chan error, writers+2)
	group.Go(func() { results <- settings.AcceptPrivacyPolicy(path) })
	group.Go(func() { results <- settings.EnsureTOML(path) })
	for i := range writers {
		group.Go(func() {
			results <- settings.Update(path, func(s *settings.Settings) error {
				s.Sources.Claude.ExcludedAutoPaths = append(s.Sources.Claude.ExcludedAutoPaths, fmt.Sprintf("C:/synthetic/excluded/%02d", i))
				return nil
			})
		})
	}
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	s, err := settings.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Timezone == nil || *s.Timezone != "Asia/Tokyo" || s.Sources.Codex == nil || s.Sources.Codex.Enabled ||
		s.Sources.Claude == nil || len(s.Sources.Claude.ExcludedAutoPaths) != writers {
		t.Fatalf("a writer lost fields: %+v", s)
	}
	if got, err := settings.ReadConsent(path); err != nil || got != settings.ConsentGranted {
		t.Fatalf("lost paired consent: %s %v", got, err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("fixture rejected")
	if err := settings.Update(path, func(s *settings.Settings) error {
		s.PrivacyPolicyAccepted = false
		return rejected
	}); !errors.Is(err, rejected) {
		t.Fatalf("Update got %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatal("declined update changed bytes", err)
	}
}

func TestResetSourceOnlyChangesItsDirectoriesAndKeepsLatestEnabled(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	writeSettingsFixture(t, path, `timezone = 'UTC'
[sources.codex]
enabled = false
auto_discover = false
excluded_auto_paths = ['C:/synthetic/default']
additional_paths = [{path='C:/synthetic/extra', enabled=false}]
[sources.claude]
enabled = false
dir = 'C:/synthetic/legacy'
`)
	if err := settings.ResetSourceToDefault(path, model.Codex); err != nil {
		t.Fatal(err)
	}
	s, err := settings.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	c, l := s.Sources.Codex, s.Sources.Claude
	if c == nil || c.Enabled || !c.AutoDiscover || len(c.ExcludedAutoPaths) != 0 || len(c.AdditionalPaths) != 0 || c.Dir != nil {
		t.Fatalf("reset did not fully default the target while keeping enabled=false: %+v", c)
	}
	if l == nil || !l.LegacyFormat || l.Enabled || l.Dir == nil || *l.Dir != "C:/synthetic/legacy" || s.Timezone == nil || *s.Timezone != "UTC" {
		t.Fatalf("reset changed unrelated legacy shape or timezone: %+v %+v", l, s)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, claude, found := strings.Cut(string(out), "[sources.claude]")
	if !found {
		t.Fatal("legacy source disappeared")
	}
	claude, _, _ = strings.Cut(claude, "[sources.")
	if strings.Contains(claude, "auto_discover") || strings.Contains(claude, "additional_paths") {
		t.Fatal("unrelated save expanded legacy source directory semantics", claude)
	}
}
