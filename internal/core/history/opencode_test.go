package history

import (
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestOpenCodeAtomicCompactionReplacement(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	key := SourceFileKey{App: model.OpenCode, Root: "/fixture", Path: "/fixture/opencode.db"}
	write := func(id string, n uint64) EventWrite {
		e := model.UsageEvent{Agent: key.App, TS: time.UnixMilli(1700000000000), SessionID: "s", RecordID: id, SourcePath: key.Path}
		scheme, value, _ := e.NativeIdentity()
		return EventWrite{EventKey: e.NativeSourceKey(), App: e.Agent, SourceFile: e.SourcePath, SessionID: &e.SessionID, RecordID: &e.RecordID, SourceUpdatedMS: e.TS.UnixMilli(),
			TS: e.TS, ObservedAt: e.TS, ModelRaw: "raw", ModelIdentity: "raw", Precedence: NativeLog, Tokens: model.TokenCounts{Input: n},
			Aliases: []EventAlias{{App: key.App, Scheme: scheme, Value: value}}, Origins: []EventOrigin{{App: key.App, Kind: "native_file", Key: e.NativeSourceKey(), ParserRevision: ParserRevision}}}
	}
	commit := func(fp string, rows ...EventWrite) (WriteSummary, error) {
		return db.WriteCollectedWithRegistrations(ctx, rows, nil, []SourceFileRecord{{Key: key, Fingerprint: fp}})
	}
	if _, err := commit("old", write("c:msg", 10)); err != nil {
		t.Fatal(err)
	}
	check := func(fp string, n, g uint64) {
		t.Helper()
		f, err := db.SourceFile(ctx, key)
		if err != nil || f.Fingerprint != fp {
			t.Fatalf("fingerprint=%q %v", f.Fingerprint, err)
		}
		if got, err := db.EventCountOf(ctx, key.App); err != nil || got != n {
			t.Fatalf("count %d %v", got, err)
		}
		if got, err := db.Generation(ctx); err != nil || got != g {
			t.Fatalf("generation %d %v", got, err)
		}
	}
	check("old", 1, 1)
	if _, err := db.db.ExecContext(ctx, `CREATE TRIGGER reject_opencode_registration BEFORE INSERT ON source_files BEGIN SELECT RAISE(ABORT,'registration failed'); END;`); err != nil {
		t.Fatal(err)
	}
	rows := []EventWrite{write("z:ev1", 3), write("z:ev2", 7)}
	if _, err := commit("new", rows...); err == nil {
		t.Fatal("expected registration failure")
	}
	check("old", 1, 1)
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER reject_opencode_registration"); err != nil {
		t.Fatal(err)
	}
	if summary, err := commit("new", rows...); err != nil || summary.Deleted != 1 || summary.Inserted != 2 {
		t.Fatalf("%+v %v", summary, err)
	}
	check("new", 2, 2)
	if _, err := commit("new", rows...); err != nil {
		t.Fatal(err)
	}
	check("new", 2, 2)
}
