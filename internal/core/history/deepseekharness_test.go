package history

import (
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func dshWrite(file string, n uint64, at int64, attempt bool) EventWrite {
	e := model.UsageEvent{Agent: model.DeepSeekHarness, SessionID: "s|A", RecordID: `["slot",1,2,0]`,
		TS: time.UnixMilli(at).UTC(), Model: "model-" + file, Project: "project-" + file,
		InputTokens: n, SourcePath: file, DSHAttempt: attempt}
	key := e.NativeSourceKey()
	return EventWrite{EventKey: key, App: e.Agent, TS: e.TS, ObservedAt: e.TS,
		ModelRaw: e.Model, ModelIdentity: e.Model, SessionID: &e.SessionID, RecordID: &e.RecordID, ProjectKey: &e.Project,
		Tokens: e.TokenCounts(), Precedence: NativeLog, SourceFile: file,
		Aliases: []EventAlias{{App: e.Agent, Scheme: "dsh-slot", Value: `["s|A",1,2,0]`}},
		Origins: []EventOrigin{{Kind: "native_file", Key: key, App: e.Agent, ParserRevision: ParserRevision}}}
}

func TestDeepSeekObservationsKeepIdentity(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	for _, n := range []uint64{150, 120, 90} {
		w := dshWrite("a", n, 1723, n == 150)
		if _, err := db.WriteCollected(ctx, []EventWrite{w}, nil); err != nil {
			t.Fatal(err)
		}
		fact := readObservationFact(t, ctx, db)
		if fact.key != w.EventKey || fact.id != 1 {
			t.Fatalf("wrong same-file correction: %+v", fact)
		}
	}
	var count int
	if err := db.db.QueryRowContext(ctx, "select count(*) from event_file_observations").Scan(&count); err != nil || count != 1 {
		t.Fatalf("per-file observations=%d: %v", count, err)
	}
}

func dshZero(file string, at int64) EventRetraction {
	w := dshWrite(file, 0, at, false)
	return EventRetraction{App: w.App, Scheme: "dsh-slot", StrongID: w.Aliases[0].Value, SourceFile: file, EventKey: w.EventKey, Rank: 2, TS: w.TS}
}

func TestDeepSeekZeroPreservesAllFiles(t *testing.T) {
	for _, order := range []string{"positive-first", "zero-first", "same-round"} {
		t.Run(order, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			write := func(w []EventWrite, z ...EventRetraction) {
				t.Helper()
				if _, err := db.WriteCollected(ctx, w, z); err != nil {
					t.Fatal(err)
				}
			}
			a, b := dshWrite("a", 80, 2, false), dshZero("b", 3)
			a.RequestSettings.ReasoningEffort = "high"
			switch order {
			case "positive-first":
				write([]EventWrite{a})
				write(nil, b)
			case "zero-first":
				write(nil, b)
				write([]EventWrite{a})
			default:
				write([]EventWrite{a}, b)
			}
			count := func(sql string, want int) {
				t.Helper()
				var n int
				if err := db.db.QueryRowContext(ctx, sql).Scan(&n); err != nil || n != want {
					t.Fatalf("%s: got %d want %d err=%v", sql, n, want, err)
				}
			}
			count("select count(*) from usage_events", 0)
			count("select count(*) from history_meta where key glob 'dsh_*'", 2)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			var err error
			db, err = Open(ctx, db.path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			partial := dshWrite("a", 150, 9, false)
			partial.DSHAddOnly = true
			write([]EventWrite{partial})
			count("select count(*) from usage_events", 0)
			lower := dshWrite("b", 60, 1, false)
			lower.RequestSettings.ReasoningEffort = "low"
			write([]EventWrite{lower})
			count("select count(*) from usage_events where reasoning_effort='high'", 1)
			count("select count(*) from event_file_observations where reasoning_effort='low'", 1)
			// A complete rescan may remove the effort without changing any tokens.
			a.RequestSettings.ReasoningEffort = ""
			write([]EventWrite{a})
			count("select count(*) from usage_events where reasoning_effort=''", 1)
			fact := readObservationFact(t, ctx, db)
			if fact.key != a.EventKey || fact.tokens != "80" || fact.project != "project-a" || fact.modelRaw != "model-a" {
				t.Fatalf("not restored: %+v", fact)
			}
			count("select count(*) from event_file_observations", 2)
			count("select count(*) from event_origins", 2)
			count("select count(*) from history_meta where key glob 'dsh_*'", 0)
			write(nil, dshZero("b", 2))
			count("select count(*) from usage_events", 1)
			write([]EventWrite{dshWrite("a", 50, 1, false)})
			count("select count(*) from usage_events", 0)
			count("select count(*) from pragma_foreign_key_check", 0)
		})
	}
}

func TestDeepSeekAndAntigravityMixedBatch(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	ag := observationTestWrite("ag", time.UnixMilli(4), 70, "model")
	ag2 := observationTestWrite("ag2", time.UnixMilli(5), 90, "model")
	if _, err := db.WriteCollected(ctx, []EventWrite{ag, dshWrite("a", 80, 2, false)}, nil); err != nil {
		t.Fatal(err)
	}
	out, err := db.WriteCollected(ctx, []EventWrite{ag2, dshWrite("c", 180, 4, true)}, []EventRetraction{{StrongID: ag.Aliases[0].Value, SourceFile: ag.SourceFile}, dshZero("a", 3)})
	if err != nil || out.Deleted != 1 || out.Updated != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	if got := readObservationFact(t, ctx, db); got.key != ag2.EventKey {
		t.Fatalf("wrong remaining event: %+v", got)
	}
}
