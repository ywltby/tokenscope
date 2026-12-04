package e2e

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestCCSCoverageFixtureKeepsNativeTailAfterMixedCursor(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	if _, err := writeIdentityFixture(root, false); err != nil {
		t.Fatal(err)
	}
	source, err := writeCCSCoverageFixture(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	dc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	data := filepath.Join(root, "tokenscope")
	utc := "UTC"
	opts := report.SummaryOptions{DataDir: data, AcceptanceRoot: root, Discovery: &dc, By: aggregate.ByDay, Timezone: &utc}
	service := report.NewService(report.ServiceConfig{})
	defer service.Close()
	if _, err = service.QueryBegin(t.Context(), opts, true); err != nil {
		t.Fatal(err)
	}
	db, err := history.Open(t.Context(), filepath.Join(data, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	importer := ccsimport.NewImporter(db)
	preview, err := importer.Preview(t.Context(), source, ccsimport.PreviewOptions{
		SourceDayTimezone: utc, MaxSourceBytes: 1 << 20, AcceptanceRoot: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = importer.Commit(t.Context(), preview.PlanID, history.KeepExisting, false); err != nil {
		t.Fatal(err)
	}
	handle, err := service.QueryBegin(t.Context(), opts, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := service.QuerySummary(t.Context(), handle.QueryID)
	if err != nil || summary.Totals.Requests != 239 {
		t.Fatalf("mixed total should not double count cover: %d, %v", summary.Totals.Requests, err)
	}
	day, limit := "2026-10-06", 200
	filter := query.EventFilter{Day: &day, Limit: &limit}
	first, err := service.QueryEvents(t.Context(), handle.QueryID, filter)
	if err != nil || first.Total != 224 || len(first.Rows) != 200 {
		t.Fatalf("mixed page one: total=%d rows=%d err=%v", first.Total, len(first.Rows), err)
	}
	filter.Before = &first.Rows[199].Cursor
	tail, err := service.QueryEvents(t.Context(), handle.QueryID, filter)
	if err != nil || len(tail.Rows) != 24 || !slices.ContainsFunc(tail.Rows, func(row query.EventRow) bool {
		return row.RecordID == "msg-acceptance-1" && row.CoveredByRollup != nil
	}) {
		t.Fatalf("mixed page two lost covered row: total=%d rows=%d err=%v", tail.Total, len(tail.Rows), err)
	}
	if !slices.ContainsFunc(first.Rows, func(row query.EventRow) bool { return row.Rollup != nil }) &&
		!slices.ContainsFunc(tail.Rows, func(row query.EventRow) bool { return row.Rollup != nil }) {
		t.Fatal("daily total missing from both mixed pages")
	}
}

func TestCCSFixtureMatchesOneAlreadyCollectedNativeRequest(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	if _, err := writeIdentityFixture(root, false); err != nil {
		t.Fatal(err)
	}
	source, err := writeCCSFixture(root)
	if err != nil {
		t.Fatal(err)
	}
	dc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	data := filepath.Join(root, "tokenscope")
	service := report.NewService(report.ServiceConfig{})
	defer service.Close()
	_, err = service.QueryBegin(t.Context(), report.SummaryOptions{DataDir: data, AcceptanceRoot: root, Discovery: &dc, By: aggregate.ByAgent}, true)
	if err != nil {
		t.Fatal(err)
	}
	db, err := history.Open(t.Context(), filepath.Join(data, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	preview, err := ccsimport.NewImporter(db).Preview(t.Context(), source, ccsimport.PreviewOptions{
		SourceDayTimezone: "Asia/Shanghai", MaxSourceBytes: 1 << 20, AcceptanceRoot: root,
	})
	if err != nil || preview.RequestsImportable != 2 || preview.WouldInsert != 1 || preview.WouldConflict != 1 ||
		preview.RollupsNew != 1 || preview.NetNewTokens.Total().String() != "830" {
		t.Fatalf("native overlap fixture: %+v, %v", preview, err)
	}
}

func TestCCSFixturePreviewIsReadOnlyAndRepeatKeepsUsage(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path, err := writeCCSFixture(root)
	if err != nil {
		t.Fatal(err)
	}
	before, err := businessFileHash(path)
	if err != nil {
		t.Fatal(err)
	}
	historyPath := filepath.Join(root, "tokenscope", "history.db")
	db, err := history.Open(t.Context(), historyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	importer := ccsimport.NewImporter(db)
	opts := ccsimport.PreviewOptions{SourceDayTimezone: "UTC", MaxSourceBytes: 1 << 20, AcceptanceRoot: root}
	preview, err := importer.Preview(t.Context(), path, opts)
	if err != nil || preview.RequestsImportable != 2 || preview.RollupsNew != 1 {
		t.Fatalf("preview: %+v, %v", preview, err)
	}
	if !importer.Discard(preview.PlanID) {
		t.Fatal("preview did not stage an independently discardable plan")
	}
	state, err := inspectCCSHistory(t.Context(), historyPath)
	if err != nil || state.Requests != 0 || state.Rollups != 0 || state.Batches != 0 {
		t.Fatalf("discard changed history: %+v, %v", state, err)
	}
	for i, zone := range []string{"UTC", "Asia/Shanghai"} {
		opts.SourceDayTimezone = zone
		preview, err := importer.Preview(t.Context(), path, opts)
		if err != nil {
			t.Fatal(err)
		}
		committed, err := importer.Commit(t.Context(), preview.PlanID, history.KeepExisting, false)
		if err != nil || committed.RequestsInserted != []uint64{2, 0}[i] {
			t.Fatalf("commit %d: %+v, %v", i, committed, err)
		}
		state, err = inspectCCSHistory(t.Context(), historyPath)
		if err != nil || state.Requests != 2 || state.Rollups != 1 || state.RollupRequests != 3 ||
			state.Batches != i+1 || state.Timezone != zone || state.RollupTokens != [4]int{900, 60, 10, 20} {
			t.Fatalf("history %d: %+v, %v", i, state, err)
		}
	}
	got, err := businessFileHash(path)
	if err != nil || got != before || len(got) != 64 {
		t.Fatalf("source bytes changed: %s -> %s, %v", before, got, err)
	}
}
