package history

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

func TestClaudeRegroupIsAtomicAcrossOldOwners(t *testing.T) {
	for _, mode := range []string{"complete", "missing member", "missing proof", "wrong owner", "CCS origin"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			at := func(s string, step uint64) EventWrite { return claudeStreamWrite(t, s, step) }
			join := func(x, y EventWrite) EventWrite {
				x.Aliases = append(x.Aliases, y.Aliases[0])
				x.Origins = append(x.Origins, y.Origins[0])
				x.ClaudeObservations = append(x.ClaudeObservations, y)
				return x
			}
			a, b, c, d := at("a", 1), at("b", 1), at("c", 2), at("d", 2)
			if _, err := db.WriteCollected(ctx, []EventWrite{join(a, b), join(c, d)}, nil); err != nil {
				t.Fatal(err)
			}
			// Both old representatives move to one destination. The two
			// remaining groups must retain the original proofs and origins.
			shared := join(at("a", 3), at("c", 3))
			shared.ClaudeObservations = append(shared.ClaudeObservations, a, c)
			writes := []EventWrite{shared, b, d}
			switch mode {
			case "missing member":
				writes = writes[:2]
			case "missing proof":
				shared.ClaudeObservations[2].Aliases = c.Aliases[:1]
			case "wrong owner":
				q := sqlcgen.New(db.db)
				if err := q.TransferOrigin(ctx, sqlcgen.TransferOriginParams{PreviousOwner: 2, Keeper: 1, Kind: "native_file", OriginKey: d.EventKey}); err != nil {
					t.Fatal(err)
				}
			case "CCS origin":
				if _, err := addOrigin(ctx, sqlcgen.New(db.db), 2, EventOrigin{App: a.App, Kind: "ccs_request", Key: "from-ccs"}); err != nil {
					t.Fatal(err)
				}
			}
			initial := codexEvidenceCounts(t, ctx, db)
			if mode != "complete" {
				got, err := db.WriteCollected(ctx, writes, nil)
				if err != nil || got.UnprovenClaude != uint64(len(writes)) || codexEvidenceCounts(t, ctx, db) != initial || len(codexBackups(t, db)) != 0 {
					t.Fatalf("incomplete proof mutated a connected owner: %+v / %v", got, err)
				}
				return
			}
			var createdBefore int64
			if err := db.reader.QueryRowContext(ctx, "SELECT created_generation FROM event_aliases WHERE identity_value=?", b.Aliases[0].Value).Scan(&createdBefore); err != nil {
				t.Fatal(err)
			}
			bad := SourceFileRecord{Key: SourceFileKey{App: "invalid"}}
			if _, err := db.WriteCollectedWithRegistrations(ctx, writes, nil, []SourceFileRecord{bad}); err == nil || codexEvidenceCounts(t, ctx, db) != initial {
				t.Fatalf("aborted regroup leaked facts or links: %v", err)
			}
			frozen, err := db.ReadSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer frozen.Close()
			owner := func(q *sqlcgen.Queries, v EventWrite) int64 {
				t.Helper()
				id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: v.EventKey})
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			for pass := range 2 {
				got, err := db.WriteCollected(ctx, writes, nil)
				if err != nil || got.UnprovenClaude != 0 || pass == 0 && (got.Merged != 1 || got.Inserted != 2) {
					t.Fatalf("pass %d: %+v / %v", pass, got, err)
				}
				if after := codexEvidenceCounts(t, ctx, db); after != [4]uint64{3, 7, 6, initial[3] + 1} || len(codexBackups(t, db)) != 2 {
					t.Fatalf("pass %d: unstable links, generation or backup count: %v", pass, after)
				}
				q := sqlcgen.New(db.reader)
				winner := owner(q, a)
				if owner(frozen.q, a) != 1 || owner(frozen.q, c) != 2 || owner(q, c) != winner || winner != 1 && winner != 2 {
					t.Fatal("prior anchors or frozen snapshot changed unexpectedly")
				}
				for _, v := range []EventWrite{b, d, at("a", 3), at("c", 3)} {
					id := owner(q, v)
					if (v.Tokens.Input == 30) != (id == winner) {
						t.Fatalf("misplaced %s on %d", v.EventKey, id)
					}
					for _, alias := range v.Aliases {
						var actual, created int64
						err := db.reader.QueryRowContext(ctx, "SELECT event_id,created_generation FROM event_aliases WHERE identity_scheme=? AND identity_value=?", alias.Scheme, alias.Value).Scan(&actual, &created)
						if err != nil || actual != id || (alias.Scheme == "claude-message" || id != winner) && created != createdBefore {
							t.Fatalf("alias %v, owner=%d want %d, generation=%d / %v", alias, actual, id, created, err)
						}
					}
				}
			}
		})
	}
}
