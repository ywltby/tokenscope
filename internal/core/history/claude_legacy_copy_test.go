package history

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestClaudeLegacyCopyAliases(t *testing.T) {
	for _, mode := range []string{"direct", "reread", "mixed"} {
		for _, update := range []string{"split", "advance"} {
			t.Run(mode+"/"+update, func(t *testing.T) {
				db, ctx := openFixtureHistory(t)
				a, z := claudeStreamWrite(t, "a", 1), claudeStreamWrite(t, "z|b", 1)
				group := func(first, other EventWrite) EventWrite {
					first.Aliases = append(first.Aliases, other.Aliases[0])
					first.Origins = append(first.Origins, other.Origins[0])
					first.ClaudeObservations = append(first.ClaudeObservations, other)
					return first
				}
				seed := group(a, z)
				if _, err := db.WriteCollected(ctx, []EventWrite{seed}, nil); err != nil {
					t.Fatal(err)
				}
				// 4133735 stored only the pipe-joined alias. An unchanged
				// reread on 18ca626 also added its encoded spelling.
				q := sqlcgen.New(db.db)
				legacy := sqlcgen.FindEventByAliasParams{App: z.App.String(), Scheme: "claude-message", Value: "z|b|m"}
				if mode == "mixed" {
					if n, err := q.AddAlias(ctx, sqlcgen.AddAliasParams{EventID: 1, App: legacy.App, Scheme: legacy.Scheme, Value: legacy.Value}); err != nil || n != 1 {
						t.Fatalf("seed mixed aliases: %d, %v", n, err)
					}
				} else {
					if n, err := q.ReplacePairAlias(ctx, sqlcgen.ReplacePairAliasParams{EventID: 1, App: legacy.App, Scheme: legacy.Scheme, OldValue: z.Aliases[0].Value, NewValue: legacy.Value}); err != nil || n != 1 {
						t.Fatalf("seed legacy alias: %d, %v", n, err)
					}
				}
				if mode == "reread" {
					if got, err := db.WriteCollected(ctx, []EventWrite{seed}, nil); err != nil || got.UnprovenClaude != 0 {
						t.Fatalf("unchanged upgrade: %+v, %v", got, err)
					}
					if links, err := q.CountClaudeLinks(ctx, 1); err != nil || links.Messages != 2 {
						t.Fatalf("unchanged upgrade retained duplicate links: %+v, %v", links, err)
					}
				}

				end := claudeStreamWrite(t, "z|b", 2)
				if mode == "direct" && update == "split" {
					event, ok := claudeRead(end)
					if !ok {
						t.Fatal("invalid terminal fixture")
					}
					companions, err := db.ClaudeCompanions(ctx, []model.UsageEvent{event})
					if err != nil || !companions["dir/a.jsonl"]["m"] {
						t.Fatalf("unchanged sibling was not requested: %v, %v", companions, err)
					}
				}
				end.ClaudeObservations = []EventWrite{z}
				writes := []EventWrite{a, end}
				want := int64(2)
				if update == "advance" {
					next := group(claudeStreamWrite(t, "a", 2), end)
					next.ClaudeObservations = append(next.ClaudeObservations, a, z)
					writes, want = []EventWrite{next}, 1
				}
				before := codexEvidenceCounts(t, ctx, db)
				if mode == "mixed" && update == "split" {
					bad := SourceFileRecord{Key: SourceFileKey{App: "invalid"}}
					if _, err := db.WriteCollectedWithRegistrations(ctx, writes, nil, []SourceFileRecord{bad}); err == nil {
						t.Fatal("invalid registration did not abort the upgrade")
					}
					if id, err := q.FindEventByAlias(ctx, legacy); err != nil || id != 1 || before != codexEvidenceCounts(t, ctx, db) {
						t.Fatalf("aborted upgrade changed the old links: %v, %v", id, err)
					}
				}
				backups := len(codexBackups(t, db))
				for pass := range 2 {
					got, err := db.WriteCollected(ctx, writes, nil)
					if err != nil || got.UnprovenClaude != 0 {
						t.Fatalf("pass %d: %+v, %v", pass, got, err)
					}
					if _, err := q.FindEventByAlias(ctx, legacy); !errors.Is(err, sql.ErrNoRows) {
						t.Fatalf("legacy spelling survived: %v", err)
					}
					key := legacy
					key.Value = z.Aliases[0].Value
					if id, err := q.FindEventByAlias(ctx, key); err != nil || id != want {
						t.Fatalf("alias owner = %d want %d: %v", id, want, err)
					}
					if row, err := q.GetEvent(ctx, want); err != nil || row.InputTokens != "20" {
						t.Fatalf("wrong terminal: %+v, %v", row, err)
					}
					if counts := codexEvidenceCounts(t, ctx, db); counts != [4]uint64{uint64(want), uint64(2 + want), uint64(5 - want), before[3] + 1} || len(codexBackups(t, db)) != backups+1 {
						t.Fatalf("pass %d: facts, aliases, origins, generation = %v, backups = %d", pass, counts, len(codexBackups(t, db)))
					}
				}
			})
		}
	}
}
