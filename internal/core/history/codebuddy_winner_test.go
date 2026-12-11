package history

import (
	"fmt"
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
