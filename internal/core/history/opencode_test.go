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

func TestOpenCodeSessionTotalsRollbackAndOverflow(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	key := SourceFileKey{App: model.OpenCode, Root: "/fixture", Path: "/fixture/opencode.db"}
	f := SourceFileRecord{Key: key, Fingerprint: "before", OpenCodeCounters: []model.OpenCodeCounter{
		{SessionID: "a", Tokens: model.TokenCounts{Output: ^uint64(0) - 1}},
		{SessionID: "b", Tokens: model.TokenCounts{Output: 5}},
	}}
	write := func() error {
		_, err := db.WriteCollectedWithRegistrations(ctx, nil, nil, []SourceFileRecord{f})
		return err
	}
	verify := func(gen uint64, amount string) {
		t.Helper()
		read, err := db.ReadSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if g, err := read.Generation(ctx); err != nil || g != gen {
			t.Fatalf("generation %d %v", g, err)
		}
		if b, conflict, err := read.OpenCodeBalance(ctx); err != nil || conflict != "" || b.Total().String() != amount {
			t.Fatalf("balance %v %q %v", b, conflict, err)
		}
	}
	if err := write(); err != nil {
		t.Fatal(err)
	}
	if err := write(); err != nil {
		t.Fatal(err)
	}
	verify(1, "18446744073709551619")
	if _, err := db.db.ExecContext(ctx, `CREATE TRIGGER reject_opencode_totals BEFORE INSERT ON source_files BEGIN SELECT RAISE(ABORT,'registration failed'); END;`); err != nil {
		t.Fatal(err)
	}
	f.Fingerprint = "after"
	f.OpenCodeCounters[1].Tokens.Output++
	if err := write(); err == nil {
		t.Fatal("expected failure")
	}
	verify(1, "18446744073709551619")
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER reject_opencode_totals"); err != nil {
		t.Fatal(err)
	}
	if err := write(); err != nil {
		t.Fatal(err)
	}
	verify(2, "18446744073709551620")
}
