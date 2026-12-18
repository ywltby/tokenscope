package history

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestAntigravityBatchUsesSeparateWinnerProjectAndModelEvidence(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	start := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	winner := observationTestWrite("winner.wal", start.Add(2*time.Minute), 80, "gemini-flash")
	modelProof := observationTestWrite("model.wal", start.Add(time.Minute), 60, "Gemini Pro (High)")
	projectProof := observationTestWrite("project.wal", start, 100, "unknown")
	project := "C:/synthetic/project"
	initial, cwd := project+"/initial", project+"/event"
	projectProof.ProjectKey, projectProof.SessionInitialCWD, projectProof.EventCWD = &project, &initial, &cwd
	out, err := db.WriteCollected(ctx, []EventWrite{winner, projectProof, modelProof}, nil)
	if err != nil || out.Inserted != 1 || out.Updated != 0 || out.AliasesAdded != 1 ||
		out.OriginsAdded != 3 || out.InsertedTokens.Input.String() != "80" {
		t.Fatalf("first collection = %+v, %v", out, err)
	}
	fact := readObservationFact(t, ctx, db)
	if fact.key != winner.EventKey || fact.tokens != "80" || fact.modelRaw != modelProof.ModelRaw ||
		fact.modelIdentity != modelProof.ModelIdentity || fact.project != project ||
		fact.initial != initial || fact.cwd != cwd || fact.observed != winner.TS.Unix() {
		t.Fatalf("winner and independent evidence projected incorrectly: %+v", fact)
	}
	var storedModel string
	if err := db.db.QueryRowContext(ctx, "SELECT model_raw FROM event_file_observations WHERE source_file=?", winner.SourceFile).
		Scan(&storedModel); err != nil || storedModel != "unknown" {
		t.Fatalf("fact overlays must not be copied into the original winner: %q, %v", storedModel, err)
	}

	// A same-file reread without concrete model evidence must not
	// invalidate its prior pairing. Keep the origin key for replay proof.
	modelProof.ModelRaw, modelProof.ModelIdentity = "orchestrator-argon", "orchestrator-argon"
	before := rollupTestGeneration(t, ctx, db)
	if got, err := db.WriteCollected(ctx, []EventWrite{modelProof}, nil); err != nil ||
		got.Unchanged != 1 || got.Updated != 0 || rollupTestGeneration(t, ctx, db) != before {
		t.Fatalf("weaker reread altered fact or generation: %+v, %v", got, err)
	}
	if err := db.db.QueryRowContext(ctx, "SELECT model_raw FROM event_file_observations WHERE source_file=?", modelProof.SourceFile).
		Scan(&storedModel); err != nil || storedModel != "Gemini Pro (High)" {
		t.Fatalf("same-file concrete model was forgotten: %q, %v", storedModel, err)
	}

	retractModel := EventRetraction{StrongID: modelProof.Aliases[0].Value, SourceFile: modelProof.SourceFile}
	if got, err := db.WriteCollected(ctx, nil, []EventRetraction{retractModel}); err != nil ||
		got.Updated+got.Unchanged+got.Deleted != 0 || rollupTestGeneration(t, ctx, db) != before {
		t.Fatalf("only removing retained evidence changed the current fact: %+v, %v", got, err)
	}
	if got := readObservationFact(t, ctx, db); got != fact {
		t.Fatalf("projection no longer retains prior project/model: %+v", got)
	}

	retractWinner := EventRetraction{StrongID: winner.Aliases[0].Value, SourceFile: winner.SourceFile}
	if got, err := db.WriteCollected(ctx, nil, []EventRetraction{retractWinner}); err != nil ||
		got.Updated != 1 || got.Deleted != 0 || rollupTestGeneration(t, ctx, db) != before+1 {
		t.Fatalf("retract winner = %+v, %v", got, err)
	}
	if got := readObservationFact(t, ctx, db); got.id != fact.id || got.key != projectProof.EventKey ||
		got.tokens != "100" || got.modelRaw != fact.modelRaw || got.project != project {
		t.Fatalf("retraction must materialize remaining fact at the same row ID: %+v", got)
	}
}

func TestAntigravitySameFileConflictingOrWriteAndRetractBatchFailsAtomically(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	start := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	one := observationTestWrite("one.wal", start, 10, "concrete-model")
	other := observationTestWrite("one.wal", start.Add(time.Second), 11, "concrete-model")
	before := rollupTestGeneration(t, ctx, db)
	for _, tc := range []struct {
		name        string
		writes      []EventWrite
		retractions []EventRetraction
	}{
		{"contradictory-terminal-observations", []EventWrite{one, other}, nil},
		{"contradictory-terminal-observations-reversed", []EventWrite{other, one}, nil},
		{"simultaneous-write-and-retract", []EventWrite{one}, []EventRetraction{{StrongID: one.Aliases[0].Value, SourceFile: one.SourceFile}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if out, err := db.WriteCollected(ctx, tc.writes, tc.retractions); err == nil {
				t.Fatalf("conflicting batch accepted: %+v", out)
			}
			var count int
			if err := db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM usage_events").Scan(&count); err != nil || count != 0 ||
				rollupTestGeneration(t, ctx, db) != before {
				t.Fatalf("conflicting batch left facts or bumped generation: %d %v", count, err)
			}
		})
	}
	if out, err := db.WriteCollected(ctx, []EventWrite{one, one}, nil); err != nil || out.Inserted != 1 || out.OriginsAdded != 1 {
		t.Fatalf("identical duplicate in a batch was not coalesced: %+v, %v", out, err)
	}
	// An authoritative observation in a later batch may move backward in
	// time or usage. It replaces the same source file's earlier snapshot.
	laterBatch := observationTestWrite("one.wal", start.Add(-time.Minute), 7, "concrete-model")
	if out, err := db.WriteCollected(ctx, []EventWrite{laterBatch}, nil); err != nil || out.Updated != 1 {
		t.Fatalf("later batch must replace its own prior observation: %+v %v", out, err)
	}
	if fact := readObservationFact(t, ctx, db); fact.key != laterBatch.EventKey || fact.tokens != "7" {
		t.Fatalf("outdated observation remained materialized: %+v", fact)
	}
}

func TestAntigravityEvidenceMustMatchStepAndSource(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	base := observationTestWrite("proof.wal", time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC), 5, "concrete-model")
	for _, tc := range []struct {
		name   string
		mutate func(*EventWrite)
	}{
		{"wrong-source", func(w *EventWrite) { w.SourceFile += "-different" }},
		{"wrong-step", func(w *EventWrite) { other := "22"; w.RecordID = &other }},
		{"zero-positive", func(w *EventWrite) { w.Tokens.Input = 0 }},
		{"not-native", func(w *EventWrite) { w.Precedence = 0 }},
		{"wrong-origin", func(w *EventWrite) { w.Origins[0].Key += "different" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := base
			w.Origins = append([]EventOrigin(nil), base.Origins...)
			tc.mutate(&w)
			if out, err := db.WriteCollected(ctx, []EventWrite{w}, nil); err == nil {
				t.Fatalf("invalid observation evidence was accepted: %+v", out)
			}
		})
	}
	var count int
	if err := db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM usage_events").Scan(&count); err != nil || count != 0 {
		t.Fatalf("bad evidence left a fact: %d %v", count, err)
	}
}

type observationTestFact struct {
	id, observed                                                int64
	key, tokens, modelRaw, modelIdentity, project, initial, cwd string
}

func readObservationFact(t *testing.T, ctx context.Context, db *DB) observationTestFact {
	t.Helper()
	var out observationTestFact
	err := db.db.QueryRowContext(ctx, `SELECT id,event_key,input_tokens,model_raw,model_identity,
		COALESCE(project_key,''),COALESCE(session_initial_cwd,''),COALESCE(event_cwd,''),observed_at_seconds
		FROM usage_events`).Scan(&out.id, &out.key, &out.tokens, &out.modelRaw, &out.modelIdentity, &out.project,
		&out.initial, &out.cwd, &out.observed)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func observationTestWrite(file string, ts time.Time, input uint64, raw string) EventWrite {
	app := model.AntigravityCLI
	source := "C:/synthetic/" + file
	session, step := "session|segment", "4"
	key := fmt.Sprintf("native|antigravity-cli|%s|0|%016x", source, input)
	return EventWrite{
		EventKey: key, App: app, TS: ts, ObservedAt: ts.Add(time.Hour),
		ModelRaw: raw, ModelIdentity: raw,
		SessionID: &session, RecordID: &step, Tokens: model.TokenCounts{Input: input},
		Precedence: NativeLog, SourceFile: source,
		Aliases: []EventAlias{{App: app, Scheme: "antigravity-cli-step", Value: session + "|" + step}},
		Origins: []EventOrigin{{Kind: "native_file", Key: key, App: app, ParserRevision: 3}},
	}
}
