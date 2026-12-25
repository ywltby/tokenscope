package history

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestQueryProjectionsRemainFrozenAndUseHistoricalVisibility(t *testing.T) {
	ctx := context.Background()
	h, err := Open(ctx, filepath.Join(testutil.RecycledTempDir(t), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	when := time.Date(2026, 2, 3, 1, 2, 3, 0, time.UTC)
	write := func(key string, app model.AgentKind, rank WritePrecedence, at time.Time, record *string) {
		_, err := h.WriteCollected(ctx, []EventWrite{{EventKey: key, App: app, TS: at, ObservedAt: at,
			ModelRaw: "sample", ModelIdentity: "sample", Precedence: rank, RecordID: record,
			Tokens: model.TokenCounts{Input: 4}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	record := "record"
	write("claude-imported", model.ClaudeCode, CcsImport, when, nil)
	write("codex-hidden", model.Codex, CcsImport, when, nil)
	write("codex-native", model.Codex, NativeLog, when.Add(1), &record)
	s, err := h.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	write("new-after-begin", model.WorkBuddy, NativeLog, when.Add(2), &record)
	var ids []int64
	var records []string
	err = s.StreamQueryRows(ctx, RowWindow{}, func(r QueryRow) error {
		ids = append(ids, r.ID)
		records = append(records, r.RecordID)
		return nil
	})
	if err != nil || !reflect.DeepEqual(records, []string{"", "record"}) {
		t.Fatalf("visible indexes %v/%v, %v", ids, records, err)
	}
	events, err := s.FetchQueryEvents(ctx, []int64{ids[1], ids[0]})
	if err != nil || len(events) != 2 {
		t.Fatalf("query events %v, %v", events, err)
	}
	repeated, err := s.FetchQuerySummary(ctx, []int64{ids[0], ids[1], ids[0]})
	if err != nil || len(repeated) != 3 || repeated[0].ID != ids[0] || repeated[1].ID != ids[1] || repeated[2].ID != ids[0] {
		t.Fatalf("query order with repeated IDs: %v, %v", repeated, err)
	}
	if _, err := s.FetchQuerySummary(ctx, []int64{ids[0], -1}); err == nil {
		t.Fatal("missing frozen row was ignored")
	}
	projected, err := s.FetchQuerySummary(ctx, ids)
	if err != nil || len(projected) != 2 || projected[0].Event.InputTokens != 4 ||
		projected[0].Event.SessionID != "" || projected[1].Event.EventCWD != nil {
		t.Fatalf("summary projection %v, %v", projected, err)
	}
	models, err := s.DistinctQueryModelIdentities(ctx, nil)
	if err != nil || !reflect.DeepEqual(models, []string{"sample"}) {
		t.Fatalf("visible model projection %v, %v", models, err)
	}
	rows, err := s.DailyRollups(ctx, QueryApps{})
	if err != nil || len(rows) != 0 {
		t.Fatalf("unexpected frozen daily rows %v, %v", rows, err)
	}
}

func TestRefreshRejectsMixedWritesAndGenerationGaps(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	read := func() (*ReadSnapshot, uint64) {
		s, err := db.ReadSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
		gen, err := s.Generation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s, gen
	}
	prev, from := read()
	check := func(name string, want bool) {
		t.Helper()
		next, to := read()
		added, ok, err := next.AddedRows(ctx, prev, from, to, QueryApps{})
		if err != nil || from == to || ok != want || (ok && len(added) != 1) {
			t.Fatalf("%s: from=%d to=%d rows=%v ok=%v err=%v", name, from, to, added, ok, err)
		}
		prev, from = next, to
	}
	write := func(rows []EventWrite, retract ...EventRetraction) {
		t.Helper()
		if _, err := db.WriteCollected(ctx, rows, retract); err != nil {
			t.Fatal(err)
		}
	}
	write([]EventWrite{dshWrite("a", 100, 100, false)})
	check("insert", true)
	write([]EventWrite{dshWrite("a", 120, 100, false), writeTestEvent("1", 10)})
	check("correction with insert", false)
	write([]EventWrite{writeTestEvent("2", 10)}, dshZero("a", 101))
	check("retraction with insert", false)
	write([]EventWrite{writeTestEvent("3", 10)})
	write([]EventWrite{writeTestEvent("4", 10)})
	check("skipped generation", false)
}
