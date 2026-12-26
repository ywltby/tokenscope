package history

import (
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func qoderWrite(app model.AgentKind, sessionID, seg, path, project string, ts time.Time, rev int64, input, output, write, read uint64) EventWrite {
	e := model.UsageEvent{
		TS: ts, Agent: app, Model: model.UnknownModel, ModelMissing: true,
		SessionID: sessionID, RecordID: seg, Project: project, SourcePath: path,
		InputTokens: input, OutputTokens: output, CacheWriteTokens: write, CacheReadTokens: read,
		QoderRevision: rev,
	}
	scheme, value, _ := e.NativeIdentity()
	return EventWrite{
		EventKey: e.NativeSourceKey(), App: app, TS: ts, ObservedAt: ts,
		ModelRaw: e.Model, ModelIdentity: e.Model, ModelMissing: true,
		SessionID: &e.SessionID, RecordID: &e.RecordID, ProjectKey: &e.Project,
		SourceFile: path, SourceUpdatedMS: rev,
		Tokens:     model.TokenCounts{Input: input, Output: output, CacheWrite: write, CacheRead: read},
		Precedence: NativeLog,
		Origins:    []EventOrigin{{Kind: "native_file", Key: e.NativeSourceKey(), App: app, ParserRevision: ParserRevision}},
		Aliases:    []EventAlias{{App: app, Scheme: scheme, Value: value}},
	}
}

func TestQoderEnrichmentCannotReplaceKnownFacts(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	ts := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	const path = "c:/fixture/p/s/state.json"
	base := qoderWrite(model.Qoder, "s", "s0", path, "C:/repo", ts, 1, 10, 5, 0, 0)
	cn := qoderWrite(model.QoderCN, "s", "s0", path, "C:/repo", ts, 1, 10, 5, 0, 0)
	cn.ProjectKey = nil
	cn.ModelRaw, cn.ModelIdentity, cn.ModelMissing = "model-a", "modela", false
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{base, cn}, nil, nil); err != nil {
		t.Fatal(err)
	}
	enriched := base
	enriched.ModelRaw, enriched.ModelIdentity, enriched.ModelMissing = "model-b", "modelb", false
	changedBuckets := enriched
	changedBuckets.Tokens.Input--
	changedBuckets.Tokens.Output++
	changedProject := enriched
	other := "C:/other"
	changedProject.ProjectKey = &other
	changedModel := cn
	changedModel.ProjectKey = base.ProjectKey
	changedModel.ModelRaw, changedModel.ModelIdentity = "model-b", "modelb"
	for _, bad := range []EventWrite{changedBuckets, changedProject, changedModel} {
		files := []SourceFileRecord{
			{Key: SourceFileKey{App: model.Qoder, Root: "root", Path: path}, Fingerprint: "ok"},
			{Key: SourceFileKey{App: model.QoderCN, Root: "root", Path: path}, Fingerprint: "ok"},
		}
		sum, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{bad}, nil, files)
		if err != nil || sum.Conflicts != 1 || sum.Updated != 0 {
			t.Errorf("incompatible %s enrichment: sum=%+v err=%v", bad.App, sum, err)
		}
		for _, f := range files {
			stored, err := db.SourceFile(ctx, f.Key)
			if err != nil || (stored.Fingerprint == "") != (bad.App == f.Key.App) {
				t.Errorf("conflict in %s, registration for %s: fingerprint=%q err=%v", bad.App, f.Key.App, stored.Fingerprint, err)
			}
		}
	}
	cn.ProjectKey = base.ProjectKey
	sum, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{enriched, cn}, nil, nil)
	if err != nil || sum.Updated != 2 || sum.Conflicts != 0 {
		t.Fatalf("compatible enrichment: sum=%+v err=%v", sum, err)
	}
}

func TestQoderRequestCountEnrichmentAndStorage(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	ts := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	row := qoderWrite(model.Qoder, "s", "seg", "p", "C:/repo", ts, 1, 10, 2, 3, 4)
	cn := qoderWrite(model.QoderCN, "s", "seg", "p", "C:/repo", ts, 1, 10, 2, 3, 4)
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{row, cn}, nil, nil); err != nil {
		t.Fatal(err)
	}
	row.ObservedRequests = 40
	row.ModelRaw, row.ModelIdentity = "Auto", "route"
	sum, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{row}, nil, nil)
	if err != nil || sum.Updated != 1 {
		t.Fatal(sum, err)
	}
	row.ObservedRequests = 5
	sum, err = db.WriteCollectedWithRegistrations(ctx, []EventWrite{row}, nil, nil)
	if err != nil || sum.Conflicts != 1 {
		t.Fatal(sum, err)
	}
	snap, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	_, requests, err := snap.StorageCounts(ctx, []model.AgentKind{model.Qoder, model.QoderCN})
	if err != nil || requests != 41 {
		t.Fatalf("requests %d err %v", requests, err)
	}
	if facts, err := db.EventCountOf(ctx, model.Qoder); err != nil || facts != 1 {
		t.Fatalf("facts %d err %v", facts, err)
	}
}

func TestQoderReplayFillsRequestUsageWithoutChangingKnownFacts(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	row := qoderWrite(model.QoderCN, "s", "seg", "p", "C:/repo", time.Unix(99, 0).UTC(), 1, 10, 5, 0, 0)
	row.ObservedRequests = 2
	row.ModelRaw, row.ModelIdentity = "Auto", "old"
	write := func(w EventWrite, update, conflict int) {
		t.Helper()
		sum, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, nil)
		if err != nil || int(sum.Updated) != update || int(sum.Conflicts) != conflict {
			t.Fatal(sum, err)
		}
	}
	write(row, 0, 0)
	row.ModelRaw, row.ModelIdentity = "auto", "raw"
	row.RequestUsage = `[{"model":"auto"},{"model":"auto"}]`
	write(row, 1, 0)
	row.RequestUsage = `[{"model":"auto","input":7,"output":4,"known":true},{"model":"auto","input":3,"output":1,"known":true}]`
	write(row, 1, 0)
	write(row, 0, 0)
	bad := row
	bad.RequestUsage = `[{"model":"auto","input":8,"output":4,"known":true},{"model":"auto","input":2,"output":1,"known":true}]`
	write(bad, 0, 1)
	bad.ObservedRequests++
	bad.RequestUsage = `[{"model":"dfmodel"},{"model":"auto"},{"model":"auto"}]`
	write(bad, 0, 1)
	write(row, 0, 0)
}

func TestQoderSessionGrowthStaleConflictAndAppIsolation(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	blockCorrectionBackup(t, db) // Normal session progress must update in place without backup.

	t1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	pathQ := "C:/fixture/.qoder/projects/p/s1/state.json"
	pathCN := "C:/fixture/.qoder-cn/projects/p/s1/state.json"

	w1 := qoderWrite(model.Qoder, "s1", "s0", pathQ, "C:/repo", t1, 1, 100, 20, 5, 40)
	wCN := qoderWrite(model.QoderCN, "s1", "s0", pathCN, "C:/repo", t1, 1, 30, 10, 0, 5)
	sum, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w1, wCN}, nil, nil)
	if err != nil || sum.Inserted != 2 {
		t.Fatalf("initial insert sum=%+v err=%v", sum, err)
	}

	// Resuming s1 in Qoder advances timestamp, revision, and tokens: must update in-place cleanly.
	w2 := qoderWrite(model.Qoder, "s1", "s0", pathQ, "C:/repo", t2, 2, 180, 35, 10, 80)
	sum, err = db.WriteCollectedWithRegistrations(ctx, []EventWrite{w2}, nil, []SourceFileRecord{
		{Key: SourceFileKey{App: model.Qoder, Root: pathQ, Path: pathQ}, Fingerprint: "fp2"},
	})
	if err != nil || sum.Updated != 1 || sum.Conflicts != 0 {
		t.Fatalf("session growth sum=%+v err=%v", sum, err)
	}

	// Older snapshot of s1 is classified Stale without overwriting accepted tokens.
	older := qoderWrite(model.Qoder, "s1", "s0", pathQ+".bak", "C:/repo", t1, 1, 90, 10, 0, 20)
	sum, err = db.WriteCollectedWithRegistrations(ctx, []EventWrite{older}, nil, nil)
	if err != nil || sum.Stale != 1 || sum.Conflicts != 0 {
		t.Fatalf("stale snapshot sum=%+v err=%v", sum, err)
	}

	// Conflicting copy at same TS with lower tokens records conflict and drops registration fingerprint.
	conflictPath := "C:/fixture/conflict/state.json"
	conflicting := qoderWrite(model.Qoder, "s1", "s0", conflictPath, "C:/repo", t2, 2, 50, 5, 0, 0)
	sum, err = db.WriteCollectedWithRegistrations(ctx, []EventWrite{conflicting}, nil, []SourceFileRecord{
		{Key: SourceFileKey{App: model.Qoder, Root: conflictPath, Path: conflictPath}, Fingerprint: "fp-bad"},
	})
	if err != nil || sum.Conflicts != 1 || sum.QoderConflicts[SourceFileKey{App: model.Qoder, Path: conflictPath}] != 1 {
		t.Fatalf("conflict summary=%+v err=%v", sum, err)
	}

	q := sqlcgen.New(db.reader)
	row, err := q.GetEvent(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if row.InputTokens != "180" || row.OutputTokens != "35" || row.ModelMissing != 1 {
		t.Fatalf("accepted Qoder row corrupted: %+v", row)
	}
	rowCN, err := q.GetEvent(ctx, 2)
	if err != nil || rowCN.App != "qoder-cn" || rowCN.InputTokens != "30" {
		t.Fatalf("Qoder CN row affected: %+v err=%v", rowCN, err)
	}
	sf, err := db.SourceFile(ctx, SourceFileKey{App: model.Qoder, Root: conflictPath, Path: conflictPath})
	if err != nil {
		t.Fatal(err)
	}
	if sf.Fingerprint != "" {
		t.Fatalf("expected conflicted source file fingerprint cleared, got %q", sf.Fingerprint)
	}
}
