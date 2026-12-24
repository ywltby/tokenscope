package report

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/antigravityide"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestAntigravityIDECollectsFixtureAndKeepsHistoryOnEvidenceConflict(t *testing.T) {
	ctx := antigravityide.WithConversationKey(t.Context(), []byte("safeCodeiumworldKeYsecretBalloon"))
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
