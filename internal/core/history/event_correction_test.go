package history

import (
	"database/sql"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestProvenCopyCorrectionVacuumPreservesPreMergeFacts(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	ts := time.Unix(5, 27).UTC()
	a := EventWrite{EventKey: "a", App: model.ClaudeCode, TS: ts, ObservedAt: ts, ModelRaw: "claude", ModelIdentity: "claude", Tokens: model.TokenCounts{Input: 81}, Precedence: NativeLog}
	b := a
	b.EventKey = "b"
	copyProof := EventAlias{App: a.App, Scheme: "claude-copy", Value: "copy-proof"}
	b.Aliases = []EventAlias{copyProof}
	if _, err := db.WriteCollected(ctx, []EventWrite{a, b}, nil); err != nil {
		t.Fatal(err)
	}
	a.Aliases = []EventAlias{copyProof}
	got, err := db.WriteCollected(ctx, []EventWrite{a}, nil)
	if err != nil || got.Merged != 1 {
		t.Fatalf("correction %+v: %v", got, err)
	}
	backups, err := filepath.Glob(filepath.Join(filepath.Dir(db.path), "history.db.correction-backup-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("correction backup(s) %v: %v", backups, err)
	}
	u := url.URL{Path: filepath.ToSlash(backups[0])}
	backup, err := driver.Open("file:" + u.EscapedPath() + "?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	original := sqlcgen.New(backup)
	live := sqlcgen.New(db.reader)
	for _, key := range []string{"a", "b"} {
		if _, err := original.FindEventByKey(ctx, key); err != nil {
			t.Fatalf("backup missing original %s: %v", key, err)
		}
	}
	if _, err := live.FindEventByKey(ctx, "b"); err != sql.ErrNoRows {
		t.Fatalf("backup completed after correction or correction did not apply: %v", err)
	}
	if id, err := live.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: string(a.App), Scheme: copyProof.Scheme, Value: copyProof.Value}); err != nil || id != 1 {
		t.Fatalf("alias was not transferred: %d %v", id, err)
	}
}

func claudeProofWrite(path, project string, in uint64) EventWrite {
	e := model.UsageEvent{Agent: model.ClaudeCode, SessionID: "s", RecordID: "m", TS: time.Unix(144, 99).UTC(), Model: "example",
		Project: project, SourcePath: path, Line: 1, InputTokens: in, OutputTokens: 10 - in}
	scheme, val, _ := e.NativeIdentity()
	key := e.NativeSourceKey()
	return EventWrite{App: e.Agent, SessionID: &e.SessionID, RecordID: &e.RecordID, TS: e.TS, ObservedAt: e.TS, ProjectKey: &e.Project,
		Tokens: e.TokenCounts(), ModelRaw: e.Model, ModelIdentity: e.Model, EventKey: key, Precedence: NativeLog,
		Origins: []EventOrigin{{Kind: "native_file", App: e.Agent, Key: key, ParserRevision: ParserRevision}},
		Aliases: []EventAlias{{App: e.Agent, Scheme: scheme, Value: val}}}
}

func TestClaudeWinnerPersistsStrongerEvidenceEvenWithSamePayload(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	a := claudeProofWrite("dir/a.jsonl", "p", 7)
	z := claudeProofWrite("dir/z.jsonl", "p", 7)
	m := claudeProofWrite("dir/m.jsonl", "different", 5)
	for _, w := range []EventWrite{a, z, m} {
		if _, err := db.WriteCollected(ctx, []EventWrite{w}, nil); err != nil {
			t.Fatal(err)
		}
	}
	q := sqlcgen.New(db.reader)
	row, err := q.GetEvent(ctx, 1)
	if err != nil || row.EventKey != a.EventKey || row.InputTokens != "7" || row.ProjectKey == nil || *row.ProjectKey != "p" {
		t.Errorf("row %+v / %v", row, err)
	}
	winner, err := q.GetMeta(ctx, "claude_winner_key:1")
	if err != nil || winner != z.EventKey {
		t.Errorf("wanted proven source %s, got %q / %v", z.EventKey, winner, err)
	}
	if class, err := db.ClassifyWrite(ctx, m); err != nil || class != Stale {
		t.Errorf("classification %s / %v", class, err)
	}
}

func TestClaudeWinnerRollbackReopenRetryAndFrozenSnapshot(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	a := claudeProofWrite("dir/a.jsonl", "C:/a", 2)
	m := claudeProofWrite("dir/m.jsonl", "C:/m", 5)
	z := claudeProofWrite("dir/z.jsonl", "C:/z", 7)
	reg := SourceFileRecord{Key: SourceFileKey{App: a.App, Root: "dir", Path: "dir/z.jsonl"}, Fingerprint: "previous"}
	for _, w := range []EventWrite{a, m} {
		if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, []SourceFileRecord{reg}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(q *sqlcgen.Queries, winner EventWrite, input string) {
		t.Helper()
		row, err := q.GetEvent(ctx, 1)
		if err != nil || row.EventKey != a.EventKey || row.InputTokens != input || !sameText(row.ProjectKey, winner.ProjectKey) {
			t.Fatalf("row %+v / %v", row, err)
		}
		key, err := q.GetMeta(ctx, "claude_winner_key:1")
		if err != nil || key != winner.EventKey {
			t.Fatalf("winner %q want %q / %v", key, winner.EventKey, err)
		}
	}
	before := codexEvidenceCounts(t, ctx, db)
	check(sqlcgen.New(db.reader), m, "5")
	reg.Fingerprint = "next"
	bad := reg
	bad.Key.App = "invalid"
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{z}, nil, []SourceFileRecord{reg, bad}); err == nil {
		t.Fatal("expected registration failure")
	}
	if after := codexEvidenceCounts(t, ctx, db); after != before {
		t.Fatalf("partial transaction %v -> %v", before, after)
	}
	if file, err := db.SourceFile(ctx, reg.Key); err != nil || file.Fingerprint != "previous" || file.Observations != 2 {
		t.Fatalf("advanced after rollback: %+v / %v", file, err)
	}
	check(sqlcgen.New(db.reader), m, "5")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	live, err := Open(ctx, db.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	old, err := live.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	check(old.q, m, "5")
	if _, err := live.WriteCollectedWithRegistrations(ctx, []EventWrite{z}, nil, []SourceFileRecord{reg}); err != nil {
		t.Fatal(err)
	}
	check(old.q, m, "5")
	check(sqlcgen.New(live.reader), z, "7")
	if file, err := live.SourceFile(ctx, reg.Key); err != nil || file.Fingerprint != "next" || file.Observations != 3 {
		t.Fatalf("retry: %+v / %v", file, err)
	}
	if backups := codexBackups(t, live); len(backups) < 2 {
		t.Fatalf("correction backups %v", backups)
	}
}

func claudeStreamWrite(t *testing.T, session string, line uint64) EventWrite {
	t.Helper()
	e := model.UsageEvent{
		Agent: model.ClaudeCode, SessionID: session, RecordID: "m", Model: "example",
		TS: time.Unix(int64(line), 99).UTC(), SourcePath: "dir/" + session + ".jsonl", Line: line,
		Project: "C:/" + session, InputTokens: 10 * line, OutputTokens: 1,
		ClaudeCopy: &model.ClaudeCopyEvidence{RequestID: "request", UUID: "shared"},
	}
	scheme, identity, _ := e.NativeIdentity()
	copyScheme, proof, ok := e.CopyIdentity()
	if !ok {
		t.Fatal("fixture needs a verifiable copy")
	}
	key := e.NativeSourceKey()
	return EventWrite{EventKey: key, App: e.Agent, Precedence: NativeLog, TS: e.TS, ObservedAt: e.TS,
		ModelRaw: e.Model, ModelIdentity: e.Model, SessionID: &e.SessionID, RecordID: &e.RecordID,
		ProjectKey: &e.Project, Tokens: e.TokenCounts(),
		Aliases: []EventAlias{{App: e.Agent, Scheme: scheme, Value: identity}, {App: e.Agent, Scheme: copyScheme, Value: proof}},
		Origins: []EventOrigin{{App: e.Agent, Kind: "native_file", Key: key, ParserRevision: ParserRevision}},
	}
}

func TestClaudeForkLinksRollBackAndRetryFromFrozenObservation(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	a, z := claudeStreamWrite(t, "a", 1), claudeStreamWrite(t, "z", 1)
	reg := SourceFileRecord{Key: SourceFileKey{App: a.App, Root: "dir", Path: "dir/a.jsonl"}, Fingerprint: "old"}
	for _, w := range []EventWrite{a, z} {
		if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, []SourceFileRecord{reg}); err != nil {
			t.Fatal(err)
		}
	}
	initial := codexEvidenceCounts(t, ctx, db)
	if initial[0] != 1 || initial[1] != 3 || initial[2] != 2 {
		t.Fatalf("expected a shared first observation: %v", initial)
	}
	next := claudeStreamWrite(t, "a", 2)
	next.ClaudeObservations = []EventWrite{a}
	writes := []EventWrite{next, z}
	reg.Fingerprint = "new"
	bad := reg
	bad.Key.App = "invalid"
	if _, err := db.WriteCollectedWithRegistrations(ctx, writes, nil, []SourceFileRecord{reg, bad}); err == nil {
		t.Fatal("registration interruption did not abort the split")
	}
	assertLinks := func(q *sqlcgen.Queries, w EventWrite, owner int64) {
		t.Helper()
		for _, alias := range w.Aliases {
			id, err := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: w.App.String(), Scheme: alias.Scheme, Value: alias.Value})
			if err != nil || id != owner {
				t.Fatalf("alias %v owner=%d want %d, err=%v", alias, id, owner, err)
			}
		}
		id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: w.EventKey})
		if err != nil || id != owner {
			t.Fatalf("origin %s owner=%d want %d, err=%v", w.EventKey, id, owner, err)
		}
	}
	assertLinks(sqlcgen.New(db.reader), z, 1)
	if after := codexEvidenceCounts(t, ctx, db); after != initial {
		t.Fatalf("aborted split leaked facts, aliases, origins or generation: %v -> %v", initial, after)
	}
	if file, err := db.SourceFile(ctx, reg.Key); err != nil || file.Fingerprint != "old" {
		t.Fatalf("aborted split changed checkpoint: %+v, %v", file, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	live, err := Open(ctx, db.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	frozen, err := live.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer frozen.Close()
	assertLinks(frozen.q, a, 1)
	for pass := range 2 {
		if _, err := live.WriteCollectedWithRegistrations(ctx, writes, nil, []SourceFileRecord{reg}); err != nil {
			t.Fatal(err)
		}
		now := sqlcgen.New(live.reader)
		assertLinks(now, next, 1)
		assertLinks(now, z, 2)
		assertLinks(frozen.q, z, 1)
		if after := codexEvidenceCounts(t, ctx, live); after != [4]uint64{2, 4, 3, initial[3] + 1} {
			t.Fatalf("pass %d changed evidence on replay: %v", pass, after)
		}
		row, err := now.GetEvent(ctx, 1)
		if err != nil || row.EventKey != a.EventKey || row.InputTokens != "20" {
			t.Fatalf("anchor lost stable key or final value: %+v, %v", row, err)
		}
	}
	if backups := codexBackups(t, live); len(backups) != 2 {
		t.Fatalf("expected backups for interrupted and committed split only: %v", backups)
	}
}

func TestClaudeForkAccountsForEveryPriorLink(t *testing.T) {
	for _, mode := range []string{"complete", "origin missing", "project conflict", "lost UUID", "CCS origin"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			// A and its two copies each contributed two native rows.
			first := func(id string) EventWrite { return claudeStreamWrite(t, id, 1) }
			shared := func(id string) EventWrite { return claudeStreamWrite(t, id, 2) }
			group := func(leader string, copies ...string) EventWrite {
				w := shared(leader)
				w.ClaudeObservations = []EventWrite{first(leader)}
				for _, id := range copies {
					v := shared(id)
					w.Aliases = append(w.Aliases, v.Aliases[0])
					w.Origins = append(w.Origins, v.Origins[0])
					w.ClaudeObservations = append(w.ClaudeObservations, first(id), v)
				}
				return w
			}
			seed := group("a", "m", "z")
			if _, err := db.WriteCollected(ctx, []EventWrite{seed}, nil); err != nil {
				t.Fatal(err)
			}
			final := claudeStreamWrite(t, "a", 3)
			final.ClaudeObservations = []EventWrite{first("a"), shared("a")}
			other := group("m", "z")
			switch mode {
			case "origin missing":
				final.ClaudeObservations = final.ClaudeObservations[1:]
			case "project conflict":
				untrusted := first("a")
				project := "C:/other"
				untrusted.ProjectKey = &project
				final.ClaudeObservations = append(final.ClaudeObservations, untrusted)
			case "lost UUID":
				final.ClaudeObservations[1].Aliases = final.ClaudeObservations[1].Aliases[:1]
			case "CCS origin":
				if _, err := addOrigin(ctx, sqlcgen.New(db.db), 1, EventOrigin{App: seed.App, Kind: "ccs_request", Key: "ccs-other"}); err != nil {
					t.Fatal(err)
				}
			}
			initial := codexEvidenceCounts(t, ctx, db)
			if initial[0] != 1 || initial[1] != 4 || initial[2] != 6 && !(mode == "CCS origin" && initial[2] == 7) {
				t.Fatalf("unexpected prior links: %v", initial)
			}
			oldProof := claudeCopyValue(seed)
			var created int64
			if err := db.reader.QueryRowContext(ctx, "SELECT created_generation FROM event_aliases WHERE identity_value=?", oldProof).Scan(&created); err != nil {
				t.Fatal(err)
			}
			writes := []EventWrite{final, other}
			for pass := range 2 {
				got, err := db.WriteCollected(ctx, writes, nil)
				if err != nil {
					t.Fatal(err)
				}
				after := codexEvidenceCounts(t, ctx, db)
				if mode != "complete" {
					if after != initial || got.UnprovenClaude != 2 || len(codexBackups(t, db)) != 0 {
						t.Fatalf("pass %d: under-proven split changed %v to %v: %+v", pass, initial, after, got)
					}
					continue
				}
				if after != [4]uint64{2, 5, 7, initial[3] + 1} || got.UnprovenClaude != 0 || len(codexBackups(t, db)) != 1 {
					t.Fatalf("pass %d: split from %v to %v: %+v", pass, initial, after, got)
				}
				q := sqlcgen.New(db.reader)
				for _, session := range []string{"a", "m", "z"} {
					want := int64(2)
					if session == "a" {
						want = 1
					}
					for _, v := range []EventWrite{first(session), shared(session)} {
						id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: v.EventKey})
						if err != nil || id != want {
							t.Fatalf("origin %q owner = %d, want %d: %v", v.EventKey, id, want, err)
						}
					}
				}
				var owner, generation int64
				if err := db.reader.QueryRowContext(ctx, "SELECT event_id,created_generation FROM event_aliases WHERE identity_value=?", oldProof).Scan(&owner, &generation); err != nil || owner != 2 || generation != created {
					t.Fatalf("shared proof changed: owner=%d created=%d, want 2 and %d: %v", owner, generation, created, err)
				}
			}
		})
	}
}

func TestClaudeLegacyWinnerRejectsConflictingReadOfOneOrigin(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	a := claudeProofWrite("dir/a.jsonl", "C:/a", 2)
	m := claudeProofWrite("dir/m.jsonl", "C:/m", 5)
	z := claudeProofWrite("dir/z.jsonl", "C:/z", 7)
	for _, w := range []EventWrite{a, m} {
		if _, err := db.WriteCollected(ctx, []EventWrite{w}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := sqlcgen.New(db.db).DeleteMeta(ctx, "claude_winner_key:1"); err != nil {
		t.Fatal(err)
	}
	conflict := claudeProofWrite("dir/m.jsonl", "C:/another", 5)
	if conflict.EventKey != m.EventKey {
		t.Fatal("the legacy fingerprint is expected to omit project")
	}
	initial := codexEvidenceCounts(t, ctx, db)
	z.ClaudeObservations = []EventWrite{a, conflict, m}
	reg := SourceFileRecord{Key: SourceFileKey{App: z.App, Root: "dir", Path: "dir/z.jsonl"}, Fingerprint: "contradiction"}
	for range 2 {
		s, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{z}, nil, []SourceFileRecord{reg})
		if err != nil || s.UnprovenClaude != 1 || codexEvidenceCounts(t, ctx, db) != initial {
			t.Fatalf("incompatible complete observations of one origin authorized a correction: %+v, %v", s, err)
		}
		row, err := sqlcgen.New(db.reader).GetEvent(ctx, 1)
		if err != nil || !sameText(row.ProjectKey, m.ProjectKey) || row.InputTokens != "5" {
			t.Fatalf("conflict should retain the old project and usage: %+v / %v", row, err)
		}
		if file, err := db.SourceFile(ctx, reg.Key); err != nil || file.Fingerprint != "" {
			t.Fatalf("unproved origin was marked cacheable: %+v, %v", file, err)
		}
	}
}

func TestCollectedFactAndSourceRegistrationCommitTogether(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	now := time.Unix(5, 27).UTC()
	w := EventWrite{EventKey: "collected", App: model.ClaudeCode, TS: now, ObservedAt: now, ModelRaw: "test", ModelIdentity: "test", Tokens: model.TokenCounts{Input: 3}, Precedence: NativeLog}
	file := SourceFileRecord{Key: SourceFileKey{App: w.App, Root: "synthetic/root", Path: "synthetic/root/one.jsonl"}, Fingerprint: "first"}
	bad := file
	bad.Key.App = "invalid"
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, []SourceFileRecord{file, bad}); err == nil {
		t.Fatal("invalid registration committed a partial batch")
	}
	events := sqlcgen.New(db.reader)
	if _, err := events.FindEventByKey(ctx, w.EventKey); err != sql.ErrNoRows {
		t.Fatalf("rejected batch left a fact: %v", err)
	}
	if _, err := db.SourceFile(ctx, file.Key); err != sql.ErrNoRows {
		t.Fatalf("rejected batch left a registration: %v", err)
	}
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, []SourceFileRecord{file}); err != nil {
		t.Fatal(err)
	}
	if _, err := events.FindEventByKey(ctx, w.EventKey); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SourceFile(ctx, file.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := db.WriteCollectedWithRegistrations(ctx, nil, nil, []SourceFileRecord{file}); err != nil {
		t.Fatal(err)
	}
	if gen, err := db.Generation(ctx); err != nil || gen != 1 {
		t.Fatalf("fingerprint-only registration affected stats generation: %d %v", gen, err)
	}
}

func TestQuotaCorrectionTransactionRollbackRetryAndSnapshot(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	pair, reg := seedQuotaCorrection(t, db)
	before := codexEvidenceCounts(t, ctx, db)
	bad := reg
	bad.Key.App = "invalid"
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{pair.Record}, nil, []SourceFileRecord{reg, bad}, pair); err == nil {
		t.Fatal("expected registration failure")
	}
	if after := codexEvidenceCounts(t, ctx, db); after != before {
		t.Fatalf("partial correction %v -> %v", before, after)
	}
	if old, err := db.SourceFile(ctx, reg.Key); err != nil || old.ContextRevision != "7|" || old.Observations != 1 {
		t.Fatalf("checkpoint advanced after rollback: %+v / %v", old, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(ctx, db.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	snap, err := again.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	assertProof := func(q *sqlcgen.Queries, corrected bool) {
		t.Helper()
		_, weakErr := q.FindEventByKey(ctx, pair.Count.EventKey)
		alias := pair.Count.Aliases[0]
		_, aliasErr := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: alias.App.String(), Scheme: alias.Scheme, Value: alias.Value})
		owner, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: pair.Count.EventKey})
		if err != nil || corrected && (weakErr != sql.ErrNoRows || aliasErr != sql.ErrNoRows || owner != 1) || !corrected && (weakErr != nil || aliasErr != nil || owner != 2) {
			t.Fatalf("corrected=%v key=%v alias=%v owner=%d / %v", corrected, weakErr, aliasErr, owner, err)
		}
	}
	assertProof(snap.q, false)
	got, err := again.WriteCollectedWithRegistrations(ctx, []EventWrite{pair.Record}, nil, []SourceFileRecord{reg}, pair)
	if err != nil || got.Deleted != 1 || got.Inserted != 0 || len(codexBackups(t, again)) != 2 {
		t.Fatalf("retry: %+v / %v", got, err)
	}
	assertProof(snap.q, false)
	assertProof(sqlcgen.New(again.reader), true)
	if final := codexEvidenceCounts(t, ctx, again); final != ([4]uint64{1, 1, 2, before[3] + 1}) {
		t.Fatalf("post-correction %v", final)
	}
}
