package report

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/antigravityide"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestAntigravityIDECollectsFixtureAndKeepsHistoryOnEvidenceConflict(t *testing.T) {
	ctx := antigravityide.WithConversationKey(t.Context(), []byte("TokenScope:IDE:test-only:v1:0000"))
	raw, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata/fixtures/antigravity-ide/direct.pb"))
	if err != nil {
		t.Fatal(err)
	}
	root := testutil.RecycledTempDir(t)
	writeCopy := func(root string) {
		t.Helper()
		dir := filepath.Join(root, "conversations")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "fixture-direct.pb"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeCopy(root)
	copyRoot := testutil.RecycledTempDir(t)
	writeCopy(copyRoot)
	opts := SummaryOptions{
		DataDir: filepath.Join(root, "state"), By: aggregate.ByModel,
		// The same response from a physical copy is one fact, not two requests.
		SourcePlans: []SourcePlan{{Agent: model.AntigravityIDE, Root: root}, {Agent: model.AntigravityIDE, Root: copyRoot}},
	}
	if got := resolvedSources(opts); len(got.Roots) != 0 {
		t.Fatal("a supplied root bypassed the disabled IDE setting")
	}
	opts.Settings.Sources.AntigravityIDE = &settings.SourceConfig{Enabled: true, AutoDiscover: true}
	historyPath := filepath.Join(opts.DataDir, "history.db")

	svc := NewService(ServiceConfig{})
	view, err := svc.Summary(ctx, opts)
	svc.Close()
	if err != nil || view.Totals.Requests != 1 || view.Totals.Tokens.Total().String() != "117" {
		t.Fatalf("initial IDE usage=%+v view=%+v err=%v", view.Totals, view, err)
	}
	if got := sourceFromReport(view, model.AntigravityIDE); got == nil || got.Stats.Events != 1 {
		t.Fatalf("legacy IDE report source = %+v", got)
	}
	db, err := sqliteengine.OpenReadOnly(historyPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	var groups, responses int
	if err := db.QueryRow("SELECT COUNT(*) FROM antigravity_ide_groups").Scan(&groups); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM antigravity_ide_group_responses").Scan(&responses); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if groups != 1 || responses != 1 {
		t.Fatalf("group evidence=%d/%d, want one group and one response", groups, responses)
	}

	// A matching digest reuses durable evidence without running the decoder.
	// Force the decoder to fail if it is invoked, then prove that a forced scan
	// does take that path while retaining the accepted history.
	unreadable := antigravityide.WithConversationKey(t.Context(), nil)
	cached := NewService(ServiceConfig{})
	reused, err := cached.Summary(unreadable, opts)
	if err != nil || reused.Totals.Requests != 1 || strings.Contains(strings.Join(reused.Warnings, "\n"), "会话读取失败") {
		cached.Close()
		t.Fatalf("cache hit: %v / %v", reused.Warnings, err)
	}
	force := opts
	force.Refresh = true
	rescanned, err := cached.Summary(unreadable, force)
	cached.Close()
	if err != nil || rescanned.Totals.Requests != 1 || !strings.Contains(strings.Join(rescanned.Warnings, "\n"), "会话读取失败") {
		t.Fatalf("forced read should retain accepted usage on failure: %v / %v", rescanned.Warnings, err)
	}

	// An unverified installation cannot authorize a cache hit either.
	unavailable := NewService(ServiceConfig{})
	skipped, err := unavailable.Summary(t.Context(), opts)
	statuses, statusErr := unavailable.SourceStatuses(t.Context(), opts)
	unavailable.Close()
	found := false
	for _, status := range statuses {
		if status.Agent == model.AntigravityIDE {
			for _, fault := range status.Diagnostics {
				found = found || fault.Kind == FaultLegacyIDEUnavailable
			}
		}
	}
	for i, warn := range skipped.Warnings {
		if warn == LegacyIDEUnavailable && !skipped.WarningCoveredBySource(i, statuses) {
			t.Fatal("installation warning should follow current source status")
		}
	}
	if statusErr != nil || !found {
		t.Fatalf("missing installation diagnostic in settings: %+v / %v", statuses, statusErr)
	}
	if err != nil || skipped.Totals.Requests != 1 || !strings.Contains(strings.Join(skipped.Warnings, "\n"), "1.16.5") {
		t.Fatalf("unverified IDE should skip with a warning and retain history: %+v / %v", skipped.Warnings, err)
	}

	// Flip the durable level. The next scan may not silently replace the
	// accepted summary/detail evidence, and saved usage must remain visible.
	db, err = sqliteengine.OpenReadWrite(historyPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE antigravity_ide_groups SET level = CASE level WHEN 'summary' THEN 'detail' ELSE 'summary' END`)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}

	opts.Refresh = true
	replay := NewService(ServiceConfig{})
	conflict, err := replay.Summary(ctx, opts)
	replay.Close()
	if err != nil || conflict.Totals.Requests != 1 || conflict.Totals.Tokens.Total().String() != "117" {
		t.Fatalf("conflicting replay changed accepted usage: %+v / %v", conflict.Totals, err)
	}
	if !strings.Contains(strings.Join(conflict.Warnings, "\n"), "证据冲突") {
		t.Fatalf("conflict was not disclosed: %v", conflict.Warnings)
	}
	if got := sourceFromReport(conflict, model.AntigravityIDE); got == nil || got.Stats.Events != 1 {
		t.Fatalf("conflict removed accepted source usage: %+v", got)
	}
}

func sourceFromReport(report SummaryReport, agent model.AgentKind) *SourceReport {
	for i := range report.Sources {
		if report.Sources[i].Agent == agent {
			return &report.Sources[i]
		}
	}
	return nil
}
