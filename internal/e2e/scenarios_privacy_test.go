package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPrivacyScenariosRegisterUpgradePaths(t *testing.T) {
	want := []string{
		"privacy-accept-order", "privacy-denied-business", "privacy-preseeded",
		"privacy-revision10-consent", "privacy-revision11-consent", "privacy-revision12-consent", "privacy-revision13-consent", "privacy-revision2-consent", "privacy-revision3-consent", "privacy-revision4-consent",
		"privacy-revision5-consent", "privacy-revision6-consent", "privacy-revision7-consent", "privacy-revision8-consent", "privacy-revision9-consent", "privacy-variants-close",
		"privacy-variants-corrupt",
	}
	all := privacyScenarios()
	got := slices.Sorted(maps.Keys(all))
	if !slices.Equal(got, want) {
		t.Fatalf("privacy scenarios = %q, want %q", got, want)
	}
	for _, name := range want {
		if all[name] == nil {
			t.Errorf("%s not executable", name)
		}
	}
}

func TestPrivacyConsentFixtureShapes(t *testing.T) {
	for revision := 2; revision <= 14; revision++ {
		raw := privacyConsentFixture(revision, "")
		if err := verifyPrivacyConsentBytes(raw, revision); err != nil {
			t.Fatalf("revision %d: %v", revision, err)
		}
		if revision < 14 && verifyPrivacyConsentBytes(raw, 14) == nil {
			t.Fatalf("revision %d was accepted as current", revision)
		}
	}
	for _, invalid := range [][]byte{
		[]byte("privacy_policy_accepted = \"true\"\nprivacy_policy_revision = 14\n"),
		bytes.Replace(privacyConsentFixture(14, ""), []byte("user_agreement_revision = 14"), []byte("user_agreement_revision = 6"), 1),
		append(privacyConsentFixture(14, ""), 0xff),
		append(privacyConsentFixture(14, ""), []byte("[broken]\nx =\n")...),
	} {
		if verifyPrivacyConsentBytes(invalid, int(settings.PrivacyPolicyRevision)) == nil {
			t.Errorf("invalid paired consent accepted: %q", invalid)
		}
	}
}

func TestPrivacyTraceRequiresSingleOrderedVerifiedConsentWrite(t *testing.T) {
	raw := privacyConsentFixture(int(settings.PrivacyPolicyRevision), "")
	h := fnv.New64a()
	_, _ = h.Write(raw)
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	good := []privacyTraceEntry{
		{Seq: 1, Event: "settings_write", Origin: "privacy_consent", Path: path},
		{Seq: 2, Event: "consent_saved", Path: path, SettingsBytes: hex.EncodeToString(raw)},
		{Seq: 3, Event: "business_init"},
		{Seq: 4, Event: "settings_write", Origin: "legacy_ui_prefs_migration", Path: path},
		{Seq: 5, Event: "history_open"},
		{Seq: 6, Event: "source_root_read"},
	}
	good[1].SettingsHash.Algorithm = "fnv1a64"
	good[1].SettingsHash.Value = fmt.Sprintf("%016x", h.Sum64())
	if err := verifyPrivacyTraceOrder(good, path, false); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func([]privacyTraceEntry){
		"business before consent": func(rows []privacyTraceEntry) { rows[0].Event = "history_open" },
		"multiple consent writes": func(rows []privacyTraceEntry) { rows[3].Origin = "privacy_consent" },
		"missing history":         func(rows []privacyTraceEntry) { rows[4].Event = "unrelated" },
		"duplicate init":          func(rows []privacyTraceEntry) { rows[4].Event = "business_init" },
		"wrong hash":              func(rows []privacyTraceEntry) { rows[1].SettingsHash.Value = "0000000000000000" },
		"wrong path":              func(rows []privacyTraceEntry) { rows[1].Path = "foreign-settings.toml" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			rows := slices.Clone(good)
			change(rows)
			if err := verifyPrivacyTraceOrder(rows, path, false); err == nil {
				t.Fatal("invalid acceptance trace order was approved")
			}
		})
	}
}

func TestPrivacyFingerprintDetectsSameSizeRewriteAndNewBusinessFiles(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	one := filepath.Join(root, "settings.toml")
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(one, "a")
	before, err := privacyFingerprint(root)
	if err != nil {
		t.Fatal(err)
	}
	write(one, "b")
	write(filepath.Join(root, "history.db"), "sqlite fixture")
	if err := os.Mkdir(filepath.Join(root, "logs"), 0700); err != nil {
		t.Fatal(err)
	}
	after, err := privacyFingerprint(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := privacyChanged(before, after); !slices.Equal(got, []string{"history.db", "logs", "settings.toml"}) {
		t.Fatalf("expected rewritten settings, new history and empty log directory, got %v", got)
	}
}

func TestPrivacyLegacyFixtureIsReadableByProduct(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	host := filepath.Join(root, "local")
	isolated := filepath.Join(root, "root")
	dbs := []string{privacyLegacyDB(privacyHostWebView(host)), privacyLegacyDB(filepath.Join(isolated, "webview"))}
	for _, db := range dbs {
		if err := writePrivacyLevelDB(db, privacyIsolatedPreferences); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LOCALAPPDATA", host)
	cfg, err := acceptance.ValidateAcceptanceEnv(isolated, "", acceptance.BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(isolated, "settings.toml")
	if err := os.WriteFile(dest, privacyConsentFixture(int(settings.PrivacyPolicyRevision), ""), 0600); err != nil {
		t.Fatal(err)
	}
	ok, err := settings.MigrateLegacyWebViewPrefs(dest, &cfg)
	if err != nil || !ok {
		t.Fatalf("synthetic LevelDB migration = %t, %v", ok, err)
	}
	got, err := settings.Load(dest)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyPrivacyMigration(got, &privacyIsolatedPreferences); err != nil {
		t.Fatal(err)
	}
}

func TestPrivacyPreseededFixtureLeavesValidSQLiteSidecarsAndPriceSnapshots(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	c := &Case{Ctx: context.Background(), Root: root, Data: filepath.Join(root, "tokenscope")}
	if err := seedPrivacyBusiness(c, true); err != nil {
		t.Fatal(err)
	}
	m, err := modelsdev.LoadSnapshot(filepath.Join(c.Data, "pricing-modelsdev.json"))
	if err != nil || m == nil || len(m.Entries) != 1 {
		t.Fatalf("models.dev fixture: %+v %v", m, err)
	}
	o, err := openrouter.LoadSnapshot(filepath.Join(c.Data, "pricing-openrouter.json"))
	if err != nil || o == nil || len(o.Entries) != 1 {
		t.Fatalf("OpenRouter fixture: %+v %v", o, err)
	}
}

func TestPrivacyRevisionFourFixturePreservesFiveFacts(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	c := &Case{Ctx: context.Background(), Root: root, Data: filepath.Join(root, "tokenscope")}
	if _, err := seedPrivacyAntigravity(c); err != nil {
		t.Fatal(err)
	}
	svc := report.NewService(report.ServiceConfig{})
	defer svc.Close()
	agent := model.AntigravityCLI
	opts := report.SummaryOptions{
		DataDir: c.Data, Agent: &agent, By: aggregate.ByModel,
		PricingPaths: pricing.SourcePaths{External: filepath.Join(c.Data, "pricing.toml")},
		SourcePlans:  []report.SourcePlan{{Agent: agent, Root: filepath.Join(root, "sources", agent.String())}},
	}
	view, err := svc.Summary(c.Ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	tokens := view.Totals.Tokens
	if got := [4]string{tokens.Input.String(), tokens.Output.String(), tokens.CacheWrite.String(), tokens.CacheRead.String()}; got != [4]string{"110", "38", "5", "26"} || view.Totals.Requests != 5 {
		t.Fatalf("synthetic Antigravity totals = %v with %d requests", got, view.Totals.Requests)
	}
	if slices.ContainsFunc(view.Groups, func(g aggregate.Group) bool { return g.Key == "unknown" }) ||
		!slices.ContainsFunc(view.Groups, func(g aggregate.Group) bool {
			return g.Key == "anthropic/claudesonnet45" && g.Label != nil && *g.Label == "Claude Sonnet 4.5 (latest)" &&
				g.Requests == 1 && !g.UnknownPricing && g.Tokens.Total().String() == "31"
		}) {
		t.Fatalf("projected priced model group not found: %+v", view.Groups)
	}
	page, err := svc.QueryEvents(c.Ctx, view.QueryID, query.EventFilter{})
	if err != nil || page.Total != 5 {
		t.Fatalf("event page = %+v, %v", page, err)
	}
	if !slices.ContainsFunc(page.Rows, func(row query.EventRow) bool {
		return row.SessionID == privacyAntigravitySession && row.RecordID == "0" && row.Model == privacyProjectedModel &&
			row.CostUSD != nil && row.CostUSD.String() == "0.0001473"
	}) {
		t.Fatalf("native projection did not price the exact child step: %+v", page)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := privacyProjectionFacts(c); err != nil {
		t.Fatal(err)
	}
}

func TestPrivacyRevisionSevenFixtureProducesCodeBuddyUsage(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	c := &Case{Ctx: t.Context(), Root: root, Data: filepath.Join(root, "tokenscope")}
	if err := seedPrivacyCodeBuddy(c); err != nil {
		t.Fatal(err)
	}
	svc := report.NewService(report.ServiceConfig{})
	defer svc.Close()
	agent := model.CodeBuddyCLI
	_, err := svc.Summary(c.Ctx, report.SummaryOptions{
		DataDir: c.Data, Agent: &agent, By: aggregate.ByModel,
		SourcePlans: []report.SourcePlan{{Agent: agent, Root: filepath.Join(root, "sources", agent.String(), "projects")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := privacyCheckCodeBuddy(c); err != nil {
		t.Fatal(err)
	}
}

func TestPrivacyRestartRejectsRepeatedLegacyReadsOrConsent(t *testing.T) {
	first := []privacyTraceEntry{
		{Seq: 1, Event: "business_init"},
		{Seq: 2, Event: "legacy_prefs_open"},
		{Seq: 3, Event: "settings_write", Origin: "legacy_ui_prefs_migration"},
	}
	second := append(slices.Clone(first), privacyTraceEntry{Seq: 4, Event: "business_init"})
	if err := verifyPrivacyRestartTrace(second, len(first)); err != nil {
		t.Fatal(err)
	}
	for _, extra := range []privacyTraceEntry{
		{Seq: 5, Event: "legacy_prefs_open"},
		{Seq: 5, Event: "settings_write", Origin: "legacy_ui_prefs_migration"},
		{Seq: 5, Event: "settings_write", Origin: "privacy_consent"},
		{Seq: 5, Event: "consent_saved"},
		{Seq: 5, Event: "business_init"},
	} {
		if err := verifyPrivacyRestartTrace(append(slices.Clone(second), extra), len(first)); err == nil {
			t.Fatalf("post-restart event should be forbidden: %+v", extra)
		}
	}
}

func TestPrivacyFixtureRefusesToOverwriteExistingData(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	c := &Case{Ctx: context.Background(), Root: root, Data: root}
	for _, check := range []struct {
		name string
		seed func() error
	}{
		{"settings.toml", func() error { return privacyWrite(filepath.Join(root, "settings.toml"), privacyConsentFixture(6, "")) }},
		{"history.db", func() error { return seedPrivacyBusiness(c, false) }},
	} {
		path := filepath.Join(root, check.name)
		const existing = "do not replace pre-existing data"
		if err := os.WriteFile(path, []byte(existing), 0600); err != nil {
			t.Fatal(err)
		}
		if err := check.seed(); !errors.Is(err, fs.ErrExist) {
			t.Errorf("%s: fixture should refuse an existing destination, got %v", check.name, err)
		}
		body, err := os.ReadFile(path)
		if err != nil || string(body) != existing {
			t.Errorf("%s: existing data changed: %q, %v", check.name, body, err)
		}
	}
}

func TestPrivacySnapshotExemptsOnlyValidatedMyGoShaderArtifacts(t *testing.T) {
	base := testutil.RecycledTempDir(t)
	c := &Case{Root: filepath.Join(base, "root"), Profile: filepath.Join(base, "profile")}
	for _, dir := range []string{c.Root, c.Profile} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	before, err := privacySnapshot(c)
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(c.Root, "framework", "MyGo", "ShaderCache")
	shader := make([]byte, 32)
	copy(shader, "DXBC")
	binary.LittleEndian.PutUint32(shader[24:], uint32(len(shader)))
	if err := privacyWrite(filepath.Join(cache, strings.Repeat("f", 64)+".dxbc"), shader); err != nil {
		t.Fatal(err)
	}
	after, err := privacySnapshot(c)
	if err != nil || len(privacyChanged(before, after)) != 0 {
		t.Fatalf("framework shader cache is not a gated business artifact: changes=%v err=%v", privacyChanged(before, after), err)
	}
	for name, body := range map[string][]byte{
		"framework/MyGo/ShaderCache/settings.toml":                        []byte("unrelated"),
		"framework/MyGo/ShaderCache/" + strings.Repeat("a", 64) + ".dxbc": []byte("DXBC incomplete"),
		"framework/MyGo/ShaderCache/data.dxbc":                            shader,
		"framework/business.db":                                           []byte("new unrelated data"),
	} {
		if err := privacyWrite(filepath.Join(c.Root, filepath.FromSlash(name)), body); err != nil {
			t.Fatal(err)
		}
	}
	after, err = privacySnapshot(c)
	if err != nil || len(privacyChanged(before, after)) != 4 {
		t.Fatalf("unrelated and malformed files must stay visible: changes=%v err=%v", privacyChanged(before, after), err)
	}
}
