package history

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// Preserve the NM05 hot-replay matrix from the pre-migration history tests.
func TestAntigravityPreservedHotReplayRepairsUnconfirmedHistoricalModels(t *testing.T) {
	for _, tc := range []struct {
		name, legacyRaw, legacyIdentity, replicaRaw, want string
	}{
		{"empty", "", "", "provider/---", "unknown"},
		{"roles", "ORCHESTRATOR-CARBON", "orchestratorcarbon", "gemini-flash-worker-agy", "unknown"},
		{"concrete-replica", "Gemini Pro Orchestrator Argon", "geminiproorchestratorargon", "provider/Real-Model", "provider/Real-Model"},
		{"none", "None", "none", "unknown", "unknown"},
		{"missing-identity", "provider/model", "", "orchestrator-neon", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			winner := preservedAGWrite("winner.jsonl", 80, "provider/old-model")
			replica := preservedAGWrite("replica.jsonl", 70, "provider/seed")
			if _, err := db.WriteCollected(ctx, []EventWrite{winner, replica}, nil); err != nil {
				t.Fatal(err)
			}
			before := preservedAGFact(t, ctx, db)
			// Emulate rows written by the old parser. A current replay of only
			// the winner must also reject invalid evidence in the other file.
			if _, err := db.db.ExecContext(ctx, "UPDATE usage_events SET model_raw=?,model_identity=? WHERE id=?",
				tc.legacyRaw, tc.legacyIdentity, before.ID); err != nil {
				t.Fatal(err)
			}
			for _, old := range []struct{ file, raw, identity string }{
				{winner.SourceFile, tc.legacyRaw, tc.legacyIdentity},
				{replica.SourceFile, tc.replicaRaw, modelid.IdentityKey(tc.replicaRaw)},
			} {
				if _, err := db.db.ExecContext(ctx, "UPDATE event_file_observations SET model_raw=?,model_identity=? WHERE event_id=? AND source_file=?",
					old.raw, old.identity, before.ID, old.file); err != nil {
					t.Fatal(err)
				}
			}
			generation := rollupTestGeneration(t, ctx, db)
			winner.ModelRaw, winner.ModelIdentity = "UnKnOwN", "unknown"
			registration := preservedAGRegistration(winner, "C:/synthetic/main", "nm-corrected")
			replay := func() WriteSummary {
				t.Helper()
				got, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{winner}, nil, []SourceFileRecord{registration})
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			if got := replay(); got.Updated != 1 || got.Inserted != 0 || got.Deleted != 0 || got.AliasesAdded != 0 || got.OriginsAdded != 0 {
				t.Fatalf("repair must update exactly the existing fact: %+v", got)
			}
			want := before
			want.ModelRaw, want.ModelIdentity = tc.want, modelid.IdentityKey(tc.want)
			if got := preservedAGFact(t, ctx, db); !reflect.DeepEqual(got, want) {
				t.Fatalf("hot replay changed more than the model pair:\n got %+v\nwant %+v", got, want)
			}
			if got := preservedAGObservationPair(t, ctx, db, winner.SourceFile); got != [2]string{"unknown", "unknown"} {
				t.Fatalf("invalid historical evidence survived the winner replay: %q", got)
			}
			if rollupTestGeneration(t, ctx, db) != generation+1 {
				t.Fatal("model repair did not advance generation exactly once")
			}
			if got := replay(); got.Unchanged != 1 || got.Updated+got.Inserted+got.Deleted+got.AliasesAdded+got.OriginsAdded != 0 ||
				rollupTestGeneration(t, ctx, db) != generation+1 {
				t.Fatalf("second hot replay was not idempotent: %+v", got)
			}
		})
	}
}

func TestAntigravityPreservedMovedObservationRetainsModelUntilNewProof(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	prior := preservedAGWrite("before/transcript.jsonl", 80, "provider/Model-X")
	moved := preservedAGWrite("after/transcript.jsonl", 80, "unknown")
	if _, err := db.WriteCollected(ctx, []EventWrite{prior}, nil); err != nil {
		t.Fatal(err)
	}
	before := preservedAGFact(t, ctx, db)
	generation := rollupTestGeneration(t, ctx, db)
	ret := EventRetraction{StrongID: prior.Aliases[0].Value, SourceFile: prior.SourceFile}
	if got, err := db.WriteCollected(ctx, []EventWrite{moved}, []EventRetraction{ret}); err != nil || got.Updated != 1 || got.Inserted != 0 || got.Deleted != 0 {
		t.Fatalf("move = %+v, %v", got, err)
	}
	want := before
	want.EventKey = moved.EventKey
	if got := preservedAGFact(t, ctx, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("move lost the historic model or changed usage/identity:\n got %+v\nwant %+v", got, want)
	}
	if got := preservedAGObservationPair(t, ctx, db, moved.SourceFile); got != [2]string{"unknown", "unknown"} {
		t.Fatalf("historic fallback became another file's current evidence: %q", got)
	}
	moved.ModelRaw, moved.ModelIdentity = "provider/Model-Z", modelid.IdentityKey("provider/Model-Z")
	if got, err := db.WriteCollected(ctx, []EventWrite{moved}, nil); err != nil || got.Updated != 1 || got.AliasesAdded != 0 || got.OriginsAdded != 0 {
		t.Fatalf("new confirmation = %+v, %v", got, err)
	}
	want.ModelRaw, want.ModelIdentity = moved.ModelRaw, moved.ModelIdentity
	if got := preservedAGFact(t, ctx, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("new proof did not replace only the retained model pair:\n got %+v\nwant %+v", got, want)
	}
	if rollupTestGeneration(t, ctx, db) != generation+2 {
		t.Fatal("move and new model confirmation must each advance generation once")
	}
	if got, err := db.WriteCollected(ctx, []EventWrite{moved}, nil); err != nil || got.Unchanged != 1 || got.Updated != 0 ||
		rollupTestGeneration(t, ctx, db) != generation+2 {
		t.Fatalf("confirmed replay = %+v, %v", got, err)
	}
}

func TestAntigravityPreservedModelAndRootCorrectionRollBackAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(testutil.RecycledTempDir(t), "history.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db != nil {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	winner := preservedAGWrite("winner.jsonl", 80, "provider/Model-X")
	replica := preservedAGWrite("replica.jsonl", 70, "provider/Model-Y")
	previous := preservedAGRegistration(winner, "C:/synthetic/original-root", "native-confirmed")
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{winner, replica}, nil, []SourceFileRecord{previous}); err != nil {
		t.Fatal(err)
	}
	before := preservedAGFact(t, ctx, db)
	generation := rollupTestGeneration(t, ctx, db)
	unavailable := previous
	unavailable.Key.Root, unavailable.ContextRevision = "C:/synthetic/alternate-root", "native-unavailable"
	unknown := winner
	unknown.ModelRaw, unknown.ModelIdentity = "UnKnOwN", "unknown"
	if got, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{unknown}, nil, []SourceFileRecord{unavailable}); err != nil ||
		got.Unchanged != 1 || got.Updated != 0 || rollupTestGeneration(t, ctx, db) != generation {
		t.Fatalf("temporary evidence loss = %+v, %v", got, err)
	}
	if got := preservedAGFact(t, ctx, db); !reflect.DeepEqual(got, before) {
		t.Fatalf("same-file unknown lost the stronger model: %+v", got)
	}
	filesBefore, err := db.SourceFiles(ctx)
	if err != nil || len(filesBefore) != 2 {
		t.Fatalf("source registrations = %+v, %v", filesBefore, err)
	}
	if old, err := db.SourceFile(ctx, previous.Key); err != nil || old.Fingerprint != "" {
		t.Fatalf("previous root context was not invalidated: %+v, %v", old, err)
	}
	if current, err := db.SourceFile(ctx, unavailable.Key); err != nil || current.Fingerprint != unavailable.Fingerprint || current.ContextRevision != unavailable.ContextRevision {
		t.Fatalf("new root did not record unavailable model context: %+v, %v", current, err)
	}
	correction := winner
	correction.ModelRaw, correction.ModelIdentity = "provider/Model-Z", modelid.IdentityKey("provider/Model-Z")
	corrected := unavailable
	corrected.ContextRevision = "native-corrected"
	if _, err := db.db.ExecContext(ctx, `CREATE TRIGGER reject_preserved_native_model BEFORE UPDATE ON source_files
WHEN NEW.context_revision = 'native-corrected'
BEGIN SELECT RAISE(ABORT, 'synthetic native model registration fault'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{correction}, nil, []SourceFileRecord{corrected}); err == nil || !strings.Contains(err.Error(), "synthetic native model registration fault") {
		t.Fatalf("expected registration failure after the model write, got %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if got := preservedAGFact(t, ctx, db); !reflect.DeepEqual(got, before) || rollupTestGeneration(t, ctx, db) != generation {
		t.Fatalf("failed transaction leaked a model change across reopening: %+v", got)
	}
	if got := preservedAGObservationPair(t, ctx, db, winner.SourceFile); got != [2]string{winner.ModelRaw, winner.ModelIdentity} {
		t.Fatalf("failed transaction leaked per-file evidence: %q", got)
	}
	if got, err := db.SourceFiles(ctx); err != nil || !reflect.DeepEqual(got, filesBefore) {
		t.Fatalf("failed transaction changed source roots/fingerprints:\n got %+v\nwant %+v\nerror %v", got, filesBefore, err)
	}
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER reject_preserved_native_model"); err != nil {
		t.Fatal(err)
	}
	if got, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{correction}, nil, []SourceFileRecord{corrected}); err != nil ||
		got.Updated != 1 || got.AliasesAdded != 0 || got.OriginsAdded != 0 {
		t.Fatalf("retry = %+v, %v", got, err)
	}
	want := before
	want.ModelRaw, want.ModelIdentity = correction.ModelRaw, correction.ModelIdentity
	if got := preservedAGFact(t, ctx, db); !reflect.DeepEqual(got, want) || rollupTestGeneration(t, ctx, db) != generation+1 {
		t.Fatalf("retry did not commit only the model correction: %+v", got)
	}
	if row, err := db.SourceFile(ctx, corrected.Key); err != nil || row.ContextRevision != corrected.ContextRevision {
		t.Fatalf("retry did not commit its source registration: %+v, %v", row, err)
	}
	if got, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{correction}, nil, []SourceFileRecord{corrected}); err != nil ||
		got.Unchanged != 1 || got.Updated != 0 || rollupTestGeneration(t, ctx, db) != generation+1 {
		t.Fatalf("corrected replay = %+v, %v", got, err)
	}
}

func preservedAGWrite(file string, input uint64, raw string) EventWrite {
	w := observationTestWrite(file, time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC), input, raw)
	// Native collection records the event timestamp as its observation time.
	w.ObservedAt = w.TS
	w.ModelIdentity = modelid.IdentityKey(raw)
	w.Tokens.Output, w.Tokens.CacheWrite, w.Tokens.CacheRead = 9, 21, 13
	project := "C:/synthetic/project"
	w.ProjectKey, w.SessionInitialCWD, w.EventCWD = &project, &project, &project
	return w
}

func preservedAGRegistration(w EventWrite, root, revision string) SourceFileRecord {
	return SourceFileRecord{
		Key:         SourceFileKey{App: model.AntigravityCLI, Root: root, Path: w.SourceFile},
		Fingerprint: "unchanged-transcript", ContextRevision: revision,
	}
}

func preservedAGFact(t *testing.T, ctx context.Context, db *DB) sqlcgen.UsageEvent {
	t.Helper()
	var count, id int64
	if err := db.reader.QueryRowContext(ctx, "SELECT count(*),min(id) FROM usage_events").Scan(&count, &id); err != nil || count != 1 {
		t.Fatalf("expected exactly one history fact: count=%d, error=%v", count, err)
	}
	row, err := sqlcgen.New(db.reader).GetEvent(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func preservedAGObservationPair(t *testing.T, ctx context.Context, db *DB, file string) [2]string {
	t.Helper()
	var pair [2]string
	if err := db.reader.QueryRowContext(ctx, "SELECT model_raw,model_identity FROM event_file_observations WHERE source_file=?", file).
		Scan(&pair[0], &pair[1]); err != nil {
		t.Fatal(err)
	}
	return pair
}
