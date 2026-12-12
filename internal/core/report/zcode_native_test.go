package report

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestZCodeSourceOwnershipAndCorrection(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	db, err := history.Open(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner := model.UsageEvent{Agent: model.ZCode, TS: time.UnixMilli(1700000000123), Model: "m",
		SessionID: "s", RecordID: "id:A", SourcePath: filepath.Join(root, "z-env.db"), Project: model.UnknownProject,
		InputTokens: 500, CacheReadTokens: 300, CacheWriteTokens: 200, OutputTokens: 100}
	backup := owner
	backup.SourcePath = filepath.Join(root, "a-default.db")
	conflicting := backup
	conflicting.OutputTokens++
	sourceKey := history.SourceFileKey{App: model.ZCode, Root: root, Path: normalizePathKey(backup.SourcePath)}
	write := func(events ...model.UsageEvent) history.WriteSummary {
		t.Helper()
		batch := buildNativeBatch(events)
		if len(batch.Writes) != len(events) || len(batch.Rejected) != 0 {
			t.Fatalf("lost observations %+v", batch)
		}
		summary, err := db.WriteCollectedWithRegistrations(ctx, batch.Writes, nil,
			[]history.SourceFileRecord{{Key: sourceKey, Fingerprint: "snapshot"}})
		if err != nil {
			t.Fatal(err)
		}
		return summary
	}
	read := func() history.Row {
		t.Helper()
		s, err := db.ReadSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var rows []history.Row
		err = s.ForEachRowBatchWindow(ctx, history.RowWindow{}, 2, func(batch []history.Row) error {
			rows = append(rows, batch...)
			return nil
		})
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows %+v %v", rows, err)
		}
		return rows[0]
	}
	summary := write(owner, conflicting)
	first := read()
	if summary.Inserted != 1 || summary.Conflicts != 1 || first.OutputTokens != "100" || first.ProjectKey != nil {
		t.Fatalf("initial ownership: summary=%+v row=%+v", summary, first)
	}
	stored, err := db.SourceFile(ctx, sourceKey)
	if err != nil || stored.Fingerprint != "" {
		t.Fatalf("conflicting source cached: %+v, %v", stored, err)
	}
	generation, err := db.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if summary = write(backup); summary.Unchanged != 1 || summary.OriginsAdded != 1 {
		t.Fatalf("matching mirror did not add exact provenance: %+v", summary)
	}
	afterMirror, err := db.Generation(ctx)
	if err != nil || afterMirror != generation {
		t.Fatalf("provenance advanced visible generation: %d => %d %v", generation, afterMirror, err)
	}
	owner.InputTokens, owner.Project, owner.Line = 450, "original-project", 42
	summary = write(backup, owner)
	row := read()
	if summary.Conflicts != 1 || summary.Updated != 1 || row.ID != first.ID || row.InputTokens != "450" ||
		row.ProjectKey == nil || *row.ProjectKey != "original-project" {
		t.Fatalf("original updated after stale mirror: summary=%+v row=%+v", summary, row)
	}
	owner.Project = "moved-session"
	if summary = write(owner); summary.Unchanged != 1 || summary.Updated != 0 {
		t.Fatalf("reassigned historical project: %+v", summary)
	}
	owner.SessionID, owner.InputTokens = "other-session", 463
	if summary = write(owner); summary.Conflicts != 1 || read().InputTokens != "450" {
		t.Fatalf("identity collision modified accepted event: %+v", summary)
	}
}

func TestZCodeUnknownModelUnaffectedByAntigravityProjection(t *testing.T) {
	event := model.UsageEvent{Agent: model.ZCode, Model: model.UnknownModel, RecordID: "r", SessionID: "s", SourcePath: "file", InputTokens: 1}
	batch := buildNativeBatchWithModels([]model.UsageEvent{event}, func(model.UsageEvent) (string, bool) {
		return "unrelated-model", true
	})
	if len(batch.Writes) != 1 || batch.Writes[0].ModelRaw != model.UnknownModel {
		t.Fatalf("ZCode model %+v", batch)
	}
}

func TestInvalidObservationCannotDisplaceValidCandidate(t *testing.T) {
	for _, app := range []model.AgentKind{model.CodeBuddyCLI, model.ZCode} {
		valid := model.UsageEvent{Agent: app, TS: time.Unix(100, 0), SessionID: "s", RecordID: `["step","m",1]`, Model: "a", InputTokens: 7, OutputTokens: 3, SourcePath: "file"}
		invalid := valid
		invalid.TS = invalid.TS.Add(time.Millisecond)
		invalid.CacheWriteSplitKnown, invalid.CacheWrite1h = true, 1
		for _, order := range [][]model.UsageEvent{{valid, invalid}, {invalid, valid}} {
			batch := buildNativeBatch(order)
			if len(batch.Writes) != 1 || batch.Rejected[app] != 1 || batch.Writes[0].EventKey != valid.NativeSourceKey() || !batch.Writes[0].TS.Equal(valid.TS) {
				t.Errorf("app=%s invalid observation won: %+v", app, batch)
			}
			files := []history.SourceFileRecord{
				{Key: history.SourceFileKey{App: app, Path: "file"}, Fingerprint: "bad"},
				{Key: history.SourceFileKey{App: app, Path: "other"}, Fingerprint: "good"},
				{Key: history.SourceFileKey{App: model.Codex, Path: "file"}, Fingerprint: "unrelated"},
			}
			if !batch.retryRejected(files) || files[0].Fingerprint != "" || files[1].Fingerprint != "good" || files[2].Fingerprint != "unrelated" {
				t.Errorf("app=%s rejected checkpoint was cached or affected another source: %+v", app, files)
			}
		}
	}
}
