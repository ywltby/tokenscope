package history

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestKeysetScansPreserveExactNanosecondAndAgentBoundsAcrossTiedBatches(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	start := time.Date(2026, 10, 4, 5, 6, 7, 123456789, time.UTC)
	end := start.Add(4 * time.Nanosecond)
	app := model.ClaudeCode
	window := RowWindow{Start: &start, End: &end, App: &app}
	type projection struct {
		id     int64
		ts     time.Time
		record string
	}
	var writes []EventWrite
	seed := func(key string, at time.Time, source model.AgentKind) projection {
		writes = append(writes, EventWrite{
			EventKey: key, App: source, TS: at, ObservedAt: at, RecordID: &key,
			ModelRaw: "synthetic-model", ModelIdentity: "syntheticmodel",
			Precedence: NativeLog, Tokens: model.TokenCounts{Input: 1},
			Aliases: []EventAlias{{App: source, Scheme: "synthetic-keyset", Value: key}},
		})
		return projection{int64(len(writes)), at, key}
	}
	seed("past-second", start.Add(-time.Second), app)
	seed("before-start", start.Add(-time.Nanosecond), app)
	// Insert later timestamps at earlier IDs to catch incorrect ID-only scans.
	inside := seed("after-start", start.Add(time.Nanosecond), app)
	last := seed("before-end", end.Add(-time.Nanosecond), app)
	seed("exactly-end", end, app)
	seed("after-end", end.Add(time.Nanosecond), app)
	seed("future-second", start.Add(time.Second), app)
	const batch, tied = 256, 515
	want := make([]projection, 0, tied+2)
	for i := range tied {
		if i == batch-1 || i == 2*batch-1 {
			// In-scope time but a different app, including at both
			// boundaries where tied history rows resume by ID.
			seed(fmt.Sprintf("wrong-app-%d", i), start, model.Codex)
		}
		want = append(want, seed(fmt.Sprintf("tied-%03d", i), start, app))
	}
	want = append(want, inside, last)
	if out, err := db.WriteCollected(ctx, writes, nil); err != nil || out.Inserted != uint64(len(writes)) {
		t.Fatalf("seeded %d/%d distinct rows: %v", out.Inserted, len(writes), err)
	}
	snapshot, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()

	check := func(t *testing.T, got []projection, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Errorf("scanned %d rows, want %d (no duplicates or omissions)", len(got), len(want))
		}
		for i := range min(len(got), len(want)) {
			if got[i] != want[i] {
				t.Fatalf("row %d: got %+v, want %+v", i, got[i], want[i])
			}
		}
	}
	t.Run("small query projection", func(t *testing.T) {
		var got []projection
		err := snapshot.StreamQueryRows(ctx, window, func(row QueryRow) error {
			got = append(got, projection{row.ID, row.TS, row.RecordID})
			return nil
		})
		check(t, got, err)
	})
	t.Run("full fact batches", func(t *testing.T) {
		var got []projection
		var pageLengths []int
		err := snapshot.ForEachRowBatchWindow(ctx, window, batch, func(rows []Row) error {
			pageLengths = append(pageLengths, len(rows))
			for _, row := range rows {
				if row.App != app.String() || row.RecordID == nil {
					return fmt.Errorf("unexpected app or record at row %d: app=%q record=%v", row.ID, row.App, row.RecordID)
				}
				got = append(got, projection{row.ID, time.Unix(row.TsSeconds, row.TsNanos).UTC(), *row.RecordID})
			}
			return nil
		})
		check(t, got, err)
		if !slices.Equal(pageLengths, []int{batch, batch, tied + 2 - 2*batch}) {
			t.Fatalf("expected three bounded batches, got %v", pageLengths)
		}
	})
}
