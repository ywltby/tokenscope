package history

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

func TestPortCodexModelRevisionAliasOwnershipControlsCorrection(t *testing.T) {
	for _, test := range []string{"foreign-owner", "same-owner"} {
		t.Run(test, func(t *testing.T) {
			db, ctx := openFixtureHistory(t)
			q := sqlcgen.New(db.reader)
			old := codexModelWrite("old", "model-a")
			corrected := codexModelWrite("proposed", "model-b")
			if _, err := db.WriteCollected(ctx, []EventWrite{old}, nil); err != nil {
				t.Fatal(err)
			}
			oldID, err := q.FindEventByKey(ctx, old.EventKey)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.ExecContext(ctx, "UPDATE usage_events SET parser_revision=1 WHERE id=?", oldID); err != nil {
				t.Fatal(err)
			}
			owner := oldID
			if test == "foreign-owner" {
				imported := codexModelWrite("older-ccs", "model-b")
				imported.Precedence = CcsImport
				imported.Origins = []EventOrigin{{Kind: "ccs_request", Key: imported.EventKey, App: imported.App, ParserRevision: 1}}
				// Seed the pre-2026-11-05 CCS fact before applying today's correction.
				if _, err := db.WriteCollected(ctx, []EventWrite{imported}, nil); err != nil {
					t.Fatal(err)
				}
				owner, err = q.FindEventByKey(ctx, imported.EventKey)
				if err != nil || owner == oldID {
					t.Fatalf("foreign fixture did not own a separate fact: %d / %v", owner, err)
				}
			} else {
				a := corrected.Aliases[0]
				if _, err := db.db.ExecContext(ctx, "INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value) VALUES(?,?,?,?)", oldID, a.App.String(), a.Scheme, a.Value); err != nil {
					t.Fatal(err)
				}
			}
			read := func(id int64) sqlcgen.UsageEvent {
				t.Helper()
				found, err := q.GetEvent(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return found
			}
			oldBefore, ownerBefore := read(oldID), read(owner)
			generation, err := db.Generation(ctx)
			if err != nil {
				t.Fatal(err)
			}
			batch := []EventWrite{corrected}
			if owner != oldID {
				independent := codexModelWrite("must-not-land", "model-z")
				independent.TS = independent.TS.Add(time.Second)
				batch = append([]EventWrite{independent}, batch...)
			}
			out, err := db.WriteCollected(ctx, batch, nil)
			after := read(oldID)
			gen, genErr := db.Generation(ctx)
			if genErr != nil {
				t.Fatal(genErr)
			}
			alias := corrected.Aliases[0]
			verify, aliasErr := q.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: alias.App.String(), Scheme: alias.Scheme, Value: alias.Value})
			if aliasErr != nil || verify != owner {
				t.Fatalf("alias changed owner: %d want %d error %v", verify, owner, aliasErr)
			}
			if owner != oldID {
				if err == nil || !strings.Contains(err.Error(), "身份冲突") || !reflect.DeepEqual(after, oldBefore) || !reflect.DeepEqual(read(owner), ownerBefore) || gen != generation {
					t.Fatalf("cross-fact model alias must reject atomically: %+v / %v, old=%+v, gen=%d", out, err, after, gen)
				}
				if _, err := q.FindEventByKey(ctx, "must-not-land"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("batch rollback incomplete: %v", err)
				}
			} else {
				want := oldBefore
				want.ModelRaw, want.ModelIdentity, want.ParserRevision = corrected.ModelRaw, corrected.ModelIdentity, ParserRevision
				if err != nil || out.ModelsCorrected != 1 || out.Inserted != 0 || out.AliasesAdded != 0 || !reflect.DeepEqual(after, want) || gen != generation+1 {
					t.Fatalf("same-row evidence did not permit sole model correction: %+v / %v, old=%+v, gen=%d", out, err, after, gen)
				}
			}
		})
	}
}
