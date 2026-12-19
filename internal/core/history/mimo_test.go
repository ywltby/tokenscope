package history

import (
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestMiMoImportCorrectionIsAtomic(t *testing.T) {
	for _, stage := range []string{"backup", "registration"} {
		t.Run(stage, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			e := model.UsageEvent{Agent: model.MiMo, Model: "m", RecordID: "request", SessionID: "session", MiMoSource: "volume-file", SourcePath: "test/mimocode.db", TS: time.Unix(100, 0)}
			scheme, key, _ := e.NativeIdentity()
			w := EventWrite{EventKey: e.NativeSourceKey(), App: e.Agent, TS: e.TS, ObservedAt: e.TS, SourceFile: e.SourcePath, ModelRaw: e.Model, ModelIdentity: e.Model, RecordID: &e.RecordID, SessionID: &e.SessionID,
				Tokens: model.TokenCounts{Input: 100}, Precedence: NativeLog, MiMoSource: e.MiMoSource, MiMoSignature: "signature", MiMoUsageSignature: "usage", MiMoStepVerified: true,
				Origins: []EventOrigin{{Kind: "native_file", Key: e.NativeSourceKey(), App: e.Agent, ParserRevision: ParserRevision}},
				Aliases: []EventAlias{{App: e.Agent, Scheme: scheme, Value: key}}}
			f := SourceFileRecord{Key: SourceFileKey{App: e.Agent, Root: e.SourcePath, Path: e.SourcePath}, Fingerprint: "before"}
			if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, []SourceFileRecord{f}); err != nil {
				t.Fatal(err)
			}
			q := sqlcgen.New(db.reader)
			before, err := q.GetEvent(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			evidence, err := q.MiMoObservations(ctx, key)
			if err != nil || len(evidence) != 1 || evidence[0].State != "native" {
				t.Fatal(err, evidence)
			}
			gen, err := db.Generation(ctx)
			if err != nil {
				t.Fatal(err)
			}
			w.MiMoImported, w.MiMoStepVerified, w.Tokens = true, false, model.TokenCounts{}
			f.Fingerprint = "after"
			files := []SourceFileRecord{f}
			if stage == "backup" {
				blockCorrectionBackup(t, db)
			} else {
				invalid := f
				invalid.Key.App = "invalid"
				files = append(files, invalid)
			}
			if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, files); err == nil {
				t.Fatal("correction should have failed")
			}
			if got, err := q.GetEvent(ctx, 1); err != nil || !reflect.DeepEqual(got, before) {
				t.Fatal(got, err)
			}
			if got, err := q.MiMoObservations(ctx, key); err != nil || !reflect.DeepEqual(got, evidence) {
				t.Fatal(got, err)
			}
			if n, err := db.Generation(ctx); err != nil || n != gen {
				t.Fatal(n, err)
			}
			if id, err := q.FindEventByAlias(ctx, miMoAlias(w)); err != nil || id != 1 {
				t.Fatal(id, err)
			}
			if got, err := db.SourceFile(ctx, f.Key); err != nil || got.Fingerprint != "before" {
				t.Fatal(got, err)
			}
			if stage == "backup" {
				return
			}
			if got, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, files[:1]); err != nil || got.Deleted != 1 {
				t.Fatal(got, err)
			}
			if _, err := q.FindEventByAlias(ctx, miMoAlias(w)); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			if got, err := q.MiMoObservations(ctx, key); err != nil || len(got) != 1 || got[0].State != "import" {
				t.Fatal(got, err)
			}
			if n, err := db.Generation(ctx); err != nil || n != gen+1 {
				t.Fatal(n, err)
			}
		})
	}
}

func TestMiMoImportOfPendingZeroDirectoryNeedsBackup(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	e := model.UsageEvent{Agent: model.MiMo, RecordID: "zero", SessionID: "session", MiMoSource: "volume-file"}
	scheme, key, _ := e.NativeIdentity()
	q := sqlcgen.New(db.db)
	if err := q.PutMiMoObservation(ctx, sqlcgen.PutMiMoObservationParams{
		RequestKey: key, SourceKey: e.NativeSourceKey(), State: "pending_step", PendingCount: 1, Signature: "prior",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.PutMiMoWorkspace(ctx, sqlcgen.PutMiMoWorkspaceParams{
		RequestKey: key, SourceKey: e.NativeSourceKey(), SourceID: e.MiMoSource, SessionID: e.SessionID, RecordID: e.RecordID, ZeroCwd: "D:/accepted",
	}); err != nil {
		t.Fatal(err)
	}
	w := EventWrite{EventKey: e.NativeSourceKey(), App: e.Agent, RecordID: &e.RecordID, SessionID: &e.SessionID, MiMoSource: e.MiMoSource, MiMoImported: true,
		Aliases: []EventAlias{{App: e.Agent, Scheme: scheme, Value: key}}}
	if backup, err := db.planMiMoImports(ctx, []EventWrite{w}); err != nil || !backup {
		t.Fatalf("backup needed=%t err=%v", backup, err)
	}
}
