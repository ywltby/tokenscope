package history

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

func TestClaudeLegacyCopyOrigins(t *testing.T) {
	for _, mode := range []string{"split", "reread", "advance", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			q := sqlcgen.New(db.db)
			a, z := claudeStreamWrite(t, "a\x1f1", 1), claudeStreamWrite(t, "z\x1f2", 1)
			pair := func(left, right EventWrite) EventWrite {
				left.Aliases = append(left.Aliases, right.Aliases[0])
				left.Origins = append(left.Origins, right.Origins[0])
				left.ClaudeObservations = []EventWrite{right}
				return left
			}
			seed := pair(a, z)
			if _, err := db.WriteCollected(ctx, []EventWrite{seed}, nil); err != nil {
				t.Fatal(err)
			}
			// 4133735 used the unframed digest for every observation.
			var oldKeys []string
			for _, w := range []EventWrite{a, z} {
				event, ok := claudeRead(w)
				if !ok {
					t.Fatal("invalid synthetic observation")
				}
				old := event.LegacyNativeSourceKey()
				oldKeys = append(oldKeys, old)
				if _, err := db.db.ExecContext(ctx, "UPDATE event_origins SET origin_key=? WHERE origin_key=?", old, w.EventKey); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.db.ExecContext(ctx, "UPDATE usage_events SET event_key=? WHERE id=1", oldKeys[0]); err != nil {
				t.Fatal(err)
			}
			if err := q.DeleteMeta(ctx, claudeWinnerKey(1)); err != nil {
				t.Fatal(err)
			}
			if mode == "reread" || mode == "advance" {
				got, err := db.WriteCollected(ctx, []EventWrite{seed}, nil)
				if err != nil || got.UnprovenClaude != 0 || got.OriginsAdded != 2 {
					t.Fatalf("unchanged reread: %+v, %v", got, err)
				}
			}
			end := claudeStreamWrite(t, *z.SessionID, 2)
			if mode != "incomplete" {
				end.ClaudeObservations = []EventWrite{z}
			}
			writes := []EventWrite{a, end}
			owner := int64(2)
			if mode == "advance" {
				next := pair(claudeStreamWrite(t, *a.SessionID, 2), end)
				next.ClaudeObservations = append(next.ClaudeObservations, a, z)
				writes, owner = []EventWrite{next}, 1
			}
			before := codexEvidenceCounts(t, ctx, db)
			for pass := range 2 {
				got, err := db.WriteCollected(ctx, writes, nil)
				if err != nil {
					t.Fatal(err)
				}
				after := codexEvidenceCounts(t, ctx, db)
				if mode == "incomplete" {
					if got.UnprovenClaude == 0 || before != after {
						t.Fatalf("missing original should retain evidence: %+v, %v", got, after)
					}
					continue
				}
				if got.UnprovenClaude != 0 || after[0] != uint64(owner) || after[3] != before[3]+1 || pass > 0 && got.OriginsAdded != 0 {
					t.Fatalf("pass %d: %+v, evidence=%v", pass, got, after)
				}
				if row, err := q.GetEvent(ctx, owner); err != nil || row.InputTokens != "20" {
					t.Fatalf("wrong terminal: %+v, %v", row, err)
				}
				for i, key := range oldKeys {
					id, err := q.FindEventByOrigin(ctx, sqlcgen.FindEventByOriginParams{Kind: "native_file", OriginKey: key})
					if err != nil || id != []int64{1, owner}[i] {
						t.Fatalf("origin %s assigned to %d: %v", key, id, err)
					}
				}
			}
		})
	}
}
