package history

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func codeBuddyWinnerFixtureWrite(name string, input, total uint64) EventWrite {
	e := model.UsageEvent{
		Agent: model.CodeBuddyCLI, TS: time.UnixMilli(1791900000123).UTC(),
		Model: "model", SessionID: "sample-session", RecordID: "[\"step\",\"sample-message\",1]",
		SourcePath: name + ".jsonl", Line: 1, InputTokens: input, OutputTokens: total - input,
	}
	scheme, value, _ := e.NativeIdentity()
	key := e.NativeSourceKey()
	return EventWrite{
		App: e.Agent, EventKey: key, TS: e.TS, ObservedAt: e.TS, Precedence: NativeLog,
		ModelRaw: e.Model, ModelIdentity: e.Model, SessionID: &e.SessionID, RecordID: &e.RecordID,
		Tokens: e.TokenCounts(), Aliases: []EventAlias{{App: e.Agent, Scheme: scheme, Value: value}},
		Origins: []EventOrigin{{App: e.Agent, Kind: "native_file", Key: key, ParserRevision: ParserRevision}},
	}
}

func TestCodeBuddyEqualPayloadAdvancesTieKeyWithoutChangingFacts(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	a := codeBuddyWinnerFixtureWrite("a", 1, 10)
	b := codeBuddyWinnerFixtureWrite("b", 7, 11)
	c := codeBuddyWinnerFixtureWrite("d", 7, 11)
	middle := codeBuddyWinnerFixtureWrite("c", 4, 11)
	for _, w := range []EventWrite{a, b} {
		if _, err := db.WriteCollected(ctx, []EventWrite{w}, nil); err != nil {
			t.Fatal(err)
		}
	}
	q := sqlcgen.New(db.db)
	id, err := q.FindEventByKey(ctx, a.EventKey)
	if err != nil {
		t.Fatal(err)
	}
	// This matching origin is already known, so re-observing it only needs
	// to promote the persisted tie key. It does not change the fact or count.
	if _, err := addOrigin(ctx, q, id, c.Origins[0]); err != nil {
		t.Fatal(err)
	}
	generation, err := db.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := db.WriteCollected(ctx, []EventWrite{c}, nil); err != nil || s.Unchanged != 1 || s.Updated != 0 || s.OriginsAdded != 0 {
		t.Fatalf("identical observation changed the fact: %+v / %v", s, err)
	}
	if after, err := db.Generation(ctx); err != nil || after != generation {
		t.Fatalf("source-rank-only advancement changed generation %d to %d: %v", generation, after, err)
	}
	if class, err := db.ClassifyWrite(ctx, middle); err != nil || class != Stale {
		t.Errorf("lower-ranked observation after equal replay: got %s / %v; want stale", class, err)
	}
	if s, err := db.WriteCollected(ctx, []EventWrite{middle}, nil); err != nil || s.Stale != 1 || s.Updated != 0 {
		t.Fatalf("lower-ranked replay changed the fact: %+v / %v", s, err)
	}
	row, err := q.GetEvent(ctx, id)
	if err != nil || row.InputTokens != "7" || row.OutputTokens != "4" || row.EventKey != a.EventKey {
		t.Fatalf("wrong durable row after equal replay: %+v / %v", row, err)
	}
	for _, w := range []EventWrite{a, b, c, middle} {
		owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: w.EventKey})
		if err != nil || owner != id {
			t.Fatalf("observation %q lost its original event owner: %d / %v", w.EventKey, owner, err)
		}
	}
}

func TestCodeBuddyLegacyTieRequiresMatchingOriginEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		proved bool
	}{
		{"recovered_winner_rejects_lower_key", true},
		{"missing_proof_cannot_replace_equal_total", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			a := codeBuddyWinnerFixtureWrite("a", 1, 10)
			b := codeBuddyWinnerFixtureWrite("b", 4, 10)
			c := codeBuddyWinnerFixtureWrite("c", 7, 10)
			q := sqlcgen.New(db.db)
			id, err := insertEvent(ctx, q, a)
			if err != nil {
				t.Fatal(err)
			}
			payload := c
			payload.EventKey = a.EventKey // the old writer kept only the anchor
			if err := updateEvent(ctx, q, id, payload, ParserRevision); err != nil {
				t.Fatal(err)
			}
			if _, err := addOrigin(ctx, q, id, a.Origins[0]); err != nil {
				t.Fatal(err)
			}
			if tc.proved {
				if _, err := addOrigin(ctx, q, id, c.Origins[0]); err != nil {
					t.Fatal(err)
				}
			}
			// More than a full page of higher-ranked-looking keys must be
			// rejected by the usage proof, not mistaken for the winner.
			for i := range 66 {
				fake := codeBuddyWinnerFixtureWrite(fmt.Sprintf("z-%02d", i), 1, 9)
				if _, err := addOrigin(ctx, q, id, fake.Origins[0]); err != nil {
					t.Fatal(err)
				}
			}
			for _, alias := range a.Aliases {
				if _, err := q.AddAlias(ctx, sqlcgen.AddAliasParams{
					EventID: id, App: alias.App.String(), Scheme: alias.Scheme, Value: alias.Value,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if class, err := db.ClassifyWrite(ctx, b); err != nil || class != Stale {
				t.Errorf("legacy tie class = %s / %v; want stale", class, err)
			}
			if s, err := db.WriteCollected(ctx, []EventWrite{b}, nil); err != nil || s.Updated != 0 || s.Stale != 1 {
				t.Fatalf("legacy equal-total tie changed usage: %+v / %v", s, err)
			}
			// A higher key can win the tie now when the stored rank is
			// proved, even though all the unrelated z-* keys sort above it.
			high := codeBuddyWinnerFixtureWrite("d", 8, 10)
			if !tc.proved {
				high = codeBuddyWinnerFixtureWrite("d", 8, 11) // strictly greater, independent of tie evidence
			}
			if s, err := db.WriteCollected(ctx, []EventWrite{high}, nil); err != nil || s.Updated != 1 {
				t.Fatalf("legitimate replacement did not win: %+v / %v", s, err)
			}
			row, err := q.GetEvent(ctx, id)
			if err != nil || row.EventKey != a.EventKey || row.InputTokens != "8" {
				t.Fatalf("wrong final row or lost anchor: %+v / %v", row, err)
			}
		})
	}
}

func TestCodeBuddyLegacyMatchesHigherProofForEachPayload(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		t.Run(fmt.Sprintf("stored_is_winner_%t", recovered), func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			q := sqlcgen.New(db.db)
			a := codeBuddyWinnerFixtureWrite("a", 2, 10)
			z := codeBuddyWinnerFixtureWrite("z", 7, 10)
			m := codeBuddyWinnerFixtureWrite("m", 4, 10)
			n := codeBuddyWinnerFixtureWrite("n", 7, 10)
			y := codeBuddyWinnerFixtureWrite("y", 5, 10)
			known, copyProject := "C:/work/known", "C:/work/copy"
			m.ProjectKey, m.SessionInitialCWD, m.EventCWD = &known, &known, &known
			n.ProjectKey, n.SessionInitialCWD, n.EventCWD = &copyProject, &copyProject, &copyProject
			if _, err := db.WriteCollected(ctx, []EventWrite{a}, nil); err != nil {
				t.Fatal(err)
			}
			id, err := q.FindEventByKey(ctx, a.EventKey)
			if err != nil {
				t.Fatal(err)
			}
			// Both fixtures start from the same legacy origin set. The
			// already-recovered row has the lower n key cached by v2.
			old, floor := m, m.EventKey
			if recovered {
				old.Tokens, floor = n.Tokens, n.EventKey
			}
			old.EventKey = a.EventKey
			if err := updateEvent(ctx, q, id, old, ParserRevision); err != nil {
				t.Fatal(err)
			}
			for _, w := range []EventWrite{m, n, z} {
				if _, err := addOrigin(ctx, q, id, w.Origins[0]); err != nil {
					t.Fatal(err)
				}
			}
			for i := range 66 {
				noise := codeBuddyWinnerFixtureWrite(fmt.Sprintf("zz-%02d", i), 6, 10)
				if _, err := addOrigin(ctx, q, id, noise.Origins[0]); err != nil {
					t.Fatal(err)
				}
			}
			if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: codeBuddyWinnerMetaKey(id), Value: floor}); err != nil {
				t.Fatal(err)
			}
			incoming, wantClass := n, Update
			if recovered {
				incoming, wantClass = y, Stale
			}
			generation, err := db.Generation(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if class, err := db.ClassifyWrite(ctx, incoming); err != nil || class != wantClass {
				t.Errorf("incoming class = %s / %v; want %s", class, err, wantClass)
			}
			if found, err := q.GetMeta(ctx, codeBuddyWinnerMetaKey(id)); err != nil || found != floor {
				t.Fatalf("classification mutated stored rank: %q / %v", found, err)
			}
			if summary, err := db.WriteCollected(ctx, []EventWrite{incoming}, nil); err != nil ||
				(!recovered && summary.Updated != 1) || (recovered && summary.Stale != 1) {
				t.Errorf("write did not match read-only classification: %+v / %v", summary, err)
			}
			if found, err := q.GetMeta(ctx, codeBuddyWinnerMetaKey(id)); err != nil || found != z.EventKey {
				t.Errorf("proof was not found on second page: got %q / %v; want %q", found, err, z.EventKey)
			}
			row, err := q.GetEvent(ctx, id)
			if err != nil || row.EventKey != a.EventKey || row.InputTokens != "7" || row.OutputTokens != "3" ||
				queryText(row.ProjectKey, "") != known || queryText(row.SessionInitialCwd, "") != known || queryText(row.EventCwd, "") != known {
				t.Errorf("wrong durable request or low-rank copy moved its directories: %+v / %v", row, err)
			}
			if recovered {
				// y's origin is new in this round, so it may advance the
				// generation once. A persistent rank-only correction may not.
				if after, err := db.Generation(ctx); err != nil || after != generation+1 {
					t.Errorf("one new origin should advance generation once: %d -> %d / %v", generation, after, err)
				}
			}
			revised := "D:/work/revised"
			z.ProjectKey, z.SessionInitialCWD, z.EventCWD = &revised, &revised, &revised
			if class, err := db.ClassifyWrite(ctx, z); err != nil || class != Update {
				t.Errorf("matching winner reload changed directory class: %s / %v", class, err)
			}
			if _, err := db.WriteCollected(ctx, []EventWrite{z}, nil); err != nil {
				t.Fatal(err)
			}
			row, err = q.GetEvent(ctx, id)
			if err != nil || queryText(row.ProjectKey, "") != revised || queryText(row.SessionInitialCwd, "") != revised ||
				queryText(row.EventCwd, "") != revised || row.EventKey != a.EventKey {
				t.Errorf("actual winner could not update its directories: %+v / %v", row, err)
			}
		})
	}
}

func TestCodeBuddyLegacyProofAndRegistrationsRollBackTogether(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	q := sqlcgen.New(db.db)
	a := codeBuddyWinnerFixtureWrite("a", 2, 10)
	m := codeBuddyWinnerFixtureWrite("m", 4, 10)
	n := codeBuddyWinnerFixtureWrite("n", 7, 10)
	y := codeBuddyWinnerFixtureWrite("y", 5, 10)
	z := codeBuddyWinnerFixtureWrite("z", 7, 10)
	id, err := insertEvent(ctx, q, a)
	if err != nil {
		t.Fatal(err)
	}
	old := m
	old.EventKey = a.EventKey
	if err := updateEvent(ctx, q, id, old, ParserRevision); err != nil {
		t.Fatal(err)
	}
	for _, w := range []EventWrite{a, m, z} {
		if _, err := addOrigin(ctx, q, id, w.Origins[0]); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: codeBuddyWinnerMetaKey(id), Value: m.EventKey}); err != nil {
		t.Fatal(err)
	}
	// Replaying m links this pre-alias row while unpersisted n proves z.
	y.CodeBuddyObservations = []EventWrite{n, m}
	regN := SourceFileRecord{
		Key:         SourceFileKey{App: y.App, Root: "/fixture/projects", Path: "/fixture/projects/n.jsonl"},
		Fingerprint: "n-fingerprint", ContextRevision: "7|codebuddy-v2",
	}
	if err := db.TouchSourceFile(ctx, regN); err != nil {
		t.Fatal(err)
	}
	regN.ContextRevision = "7|codebuddy-v3"
	regY := regN
	regY.Key.Path, regY.Fingerprint = "/fixture/projects/y.jsonl", "y-fingerprint"
	generation, err := db.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `CREATE TRIGGER reject_codebuddy_registration BEFORE INSERT ON source_files
		WHEN NEW.path = '/fixture/projects/y.jsonl' BEGIN SELECT RAISE(ABORT, 'synthetic file registration fault'); END;`); err != nil {
		t.Fatal(err)
	}
	files := []SourceFileRecord{regN, regY}
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{y}, nil, files); err == nil ||
		!strings.Contains(err.Error(), "synthetic file registration fault") {
		t.Fatalf("expected the registration fault after staging writes, got %v", err)
	}
	row, err := q.GetEvent(ctx, id)
	if err != nil || row.EventKey != a.EventKey || row.InputTokens != "4" || row.OutputTokens != "6" {
		t.Errorf("fact changed across rollback: %+v / %v", row, err)
	}
	if winner, err := q.GetMeta(ctx, codeBuddyWinnerMetaKey(id)); err != nil || winner != m.EventKey {
		t.Errorf("winner changed across rollback: %s / %v", winner, err)
	}
	for _, candidate := range []EventWrite{n, y} {
		if _, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: candidate.EventKey}); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("origin survived rollback: %v", err)
		}
	}
	alias := a.Aliases[0]
	if _, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: a.App.String(), Scheme: alias.Scheme, Value: alias.Value}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("alias survived rollback: %v", err)
	}
	if rec, err := db.SourceFile(ctx, regN.Key); err != nil || rec.ContextRevision != "7|codebuddy-v2" || rec.Observations != 1 {
		t.Errorf("file revision advanced across rollback: %+v / %v", rec, err)
	}
	if _, err := db.SourceFile(ctx, regY.Key); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("failed file was registered: %v", err)
	}
	if got, err := db.Generation(ctx); err != nil || got != generation {
		t.Errorf("generation changed across rollback: %d -> %d / %v", generation, got, err)
	}
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER reject_codebuddy_registration"); err != nil {
		t.Fatal(err)
	}
	got, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{y}, nil, files)
	if err != nil || got.Updated != 1 || got.Inserted != 0 || got.OriginsAdded != 2 || got.AliasesAdded != 1 {
		t.Fatalf("retry should change one fact and register its evidence: %+v / %v", got, err)
	}
	row, err = q.GetEvent(ctx, id)
	if err != nil || row.EventKey != a.EventKey || row.InputTokens != "7" || row.OutputTokens != "3" {
		t.Errorf("retry failed to preserve identity or restore usage: %+v / %v", row, err)
	}
	if winner, err := q.GetMeta(ctx, codeBuddyWinnerMetaKey(id)); err != nil || winner != z.EventKey {
		t.Errorf("retry missed historical proof: %s / %v", winner, err)
	}
	for _, file := range files {
		if rec, err := db.SourceFile(ctx, file.Key); err != nil || rec.ContextRevision != "7|codebuddy-v3" {
			t.Errorf("retry did not advance file revision: %+v / %v", rec, err)
		}
	}
	if got, err := db.Generation(ctx); err != nil || got != generation+1 {
		t.Errorf("retry should advance generation just once: %d -> %d / %v", generation, got, err)
	}
}

func TestCodeBuddyDirectoryBaselineSurvivesTiedWinnerEditsAndRollback(t *testing.T) {
	project, eventDir, wrong, actual := "C:/original", "C:/original/sub", "D:/wrong", "E:/actual"
	for _, tc := range []struct {
		name            string
		directory       codeBuddyDirectories
		invalidBaseline string
	}{
		{"selective_unknown", codeBuddyDirectories{Project: &project, CWD: &eventDir}, ""},
		{"all_unknown", codeBuddyDirectories{}, ""},
		{"corrupt", codeBuddyDirectories{Project: &project}, "{"},
		{"null", codeBuddyDirectories{Project: &project}, "null"},
		{"incomplete", codeBuddyDirectories{Project: &project}, "{\"Project\":\"D:/wrong\"}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			q := sqlcgen.New(db.db)
			a := codeBuddyWinnerFixtureWrite("a", 2, 10)
			m := codeBuddyWinnerFixtureWrite("m", 4, 10)
			y := codeBuddyWinnerFixtureWrite("y", 5, 10)
			z := codeBuddyWinnerFixtureWrite("z", 7, 10)
			n := codeBuddyWinnerFixtureWrite("n", 7, 10)
			tc.directory.apply(&m)
			tc.directory.apply(&y) // the prospective winner first has the same directory
			if _, err := db.WriteCollected(ctx, []EventWrite{a}, nil); err != nil {
				t.Fatal(err)
			}
			id, err := q.FindEventByKey(ctx, a.EventKey)
			if err != nil {
				t.Fatal(err)
			}
			old := m
			old.EventKey = a.EventKey
			if err := updateEvent(ctx, q, id, old, ParserRevision); err != nil {
				t.Fatal(err)
			}
			for _, w := range []EventWrite{m, z} {
				if _, err := addOrigin(ctx, q, id, w.Origins[0]); err != nil {
					t.Fatal(err)
				}
			}
			generation, err := db.Generation(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.ExecContext(ctx, "CREATE TRIGGER reject_codebuddy_directory BEFORE INSERT ON source_files BEGIN SELECT RAISE(ABORT, 'fixture directory fault'); END;"); err != nil {
				t.Fatal(err)
			}
			file := SourceFileRecord{Key: SourceFileKey{App: y.App, Root: "/fixture/projects", Path: "/fixture/projects/y.jsonl"}}
			if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{y}, nil, []SourceFileRecord{file}); err == nil || !strings.Contains(err.Error(), "fixture directory fault") {
				t.Fatalf("the late file-registration fault was not raised: %v", err)
			}
			if saved, err := readCodeBuddyDirectory(ctx, q, id); err != nil || saved != nil {
				t.Fatalf("the directory baseline was committed outside its transaction: %+v / %v", saved, err)
			}
			if after, err := db.Generation(ctx); err != nil || after != generation {
				t.Fatalf("generation moved on rollback: %d -> %d / %v", generation, after, err)
			}
			if _, err := db.db.ExecContext(ctx, "DROP TRIGGER reject_codebuddy_directory"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{y}, nil, []SourceFileRecord{file}); err != nil {
				t.Fatal(err)
			}
			y.ProjectKey, y.SessionInitialCWD, y.EventCWD = &wrong, &wrong, &wrong
			n.ProjectKey, n.SessionInitialCWD, n.EventCWD = &wrong, &wrong, &wrong
			if class, err := db.ClassifyWrite(ctx, y); err != nil || class != Update {
				t.Fatalf("an actual same-key winner cannot refresh its directory: %s / %v", class, err)
			}
			if _, err := db.WriteCollected(ctx, []EventWrite{y}, nil); err != nil {
				t.Fatal(err)
			}
			assertRow := func(input string, want codeBuddyDirectories) {
				t.Helper()
				r, err := q.GetEvent(ctx, id)
				if err != nil || r.InputTokens != input || r.EventKey != a.EventKey ||
					!sameText(r.ProjectKey, want.Project) || !sameText(r.SessionInitialCwd, want.Initial) || !sameText(r.EventCwd, want.CWD) {
					t.Fatalf("request did not keep expected identity, usage, or nullable directory evidence: %+v / %v", r, err)
				}
			}
			assertRow("5", codeBuddyDirectories{&wrong, &wrong, &wrong})
			want := tc.directory
			if tc.invalidBaseline != "" {
				if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: codeBuddyDirectoryMetaKey(id), Value: tc.invalidBaseline}); err != nil {
					t.Fatal(err)
				}
				want = codeBuddyDirectories{}
			}
			if _, err := db.WriteCollected(ctx, []EventWrite{n}, nil); err != nil {
				t.Fatal(err)
			}
			assertRow("7", want)
			z.ProjectKey, z.SessionInitialCWD, z.EventCWD = &actual, &actual, &actual
			if _, err := db.WriteCollected(ctx, []EventWrite{z}, nil); err != nil {
				t.Fatal(err)
			}
			assertRow("7", codeBuddyDirectories{&actual, &actual, &actual})

			// Strictly larger usage gets a fresh directory baseline.
			larger := codeBuddyWinnerFixtureWrite("l", 8, 11)
			larger.ProjectKey, larger.SessionInitialCWD, larger.EventCWD = &actual, &actual, &actual
			if _, err := db.WriteCollected(ctx, []EventWrite{larger}, nil); err != nil {
				t.Fatal(err)
			}
			if saved, err := readCodeBuddyDirectory(ctx, q, id); err != nil || saved != nil {
				t.Fatalf("an older tie's directory persisted into a new rank: %+v / %v", saved, err)
			}
			assertRow("8", codeBuddyDirectories{&actual, &actual, &actual})
		})
	}
}

func TestCodeBuddyProofIndexChecksCanonicalPathLineAndDigest(t *testing.T) {
	e := codeBuddyWriteUsage(codeBuddyWinnerFixtureWrite("unused", 7, 10))
	e.SourcePath, e.Line = "C:/opaque|pipe/目录.txt", ^uint64(0)
	key := e.NativeSourceKey()
	end := strings.LastIndexByte(key, '|')
	digest := key[end+1:]
	withoutPosition := key[:strings.LastIndexByte(key[:end], '|')+1]
	for _, tc := range []struct {
		name, key string
		match     bool
	}{
		{"canonical", key, true},
		{"leading_zero", withoutPosition + "01|" + digest, false},
		{"overflow", withoutPosition + "18446744073709551616|" + digest, false},
		{"blank", withoutPosition + "|" + digest, false},
		{"plus", withoutPosition + "+1|" + digest, false},
		{"uppercase", key[:end+1] + strings.ToUpper(digest), false},
		{"short_digest", key[:end+1] + digest[:15], false},
		{"other_raw_path", strings.Replace(key, "C:/", "c:/", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := codeBuddyOriginMatches(e, tc.key); got != tc.match {
				t.Fatalf("origin proof match %t, want %t", got, tc.match)
			}
		})
	}
	path, numeric, ok := parseCodeBuddyOriginKey(key)
	if !ok || path != e.SourcePath {
		t.Fatalf("canonical source key was not parsed: %q / %t", path, ok)
	}
	shared := e.PrepareContentFingerprint()
	e.InputTokens, e.OutputTokens = 1, 9
	groups := []codeBuddyProof{{fingerprint: shared}, {fingerprint: e.PrepareContentFingerprint()}, {fingerprint: shared}}
	var index codeBuddyProofIndex
	index.match(groups, key, path, numeric)
	if groups[0].key != key || groups[1].key != "" || groups[2].key != key {
		t.Fatal("digest index ignored a collision or admitted a different payload")
	}
}
