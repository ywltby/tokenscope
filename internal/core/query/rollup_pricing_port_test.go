package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestPortRollupLazyPricingAcrossEveryPage(t *testing.T) {
	db := queryTestDB(t)
	ctx := t.Context()
	utc := time.Date(2026, 5, 29, 1, 0, 0, 0, time.UTC)
	for i := range 3 {
		key := fmt.Sprintf("event-%d", i)
		queryTestWrite(t, db, key, key, utc.Add(time.Duration(i)*time.Hour))
	}
	m := NewManager(Config{})
	defer m.Close()
	days := []string{"2026-05-28", "2026-05-27", "2026-05-26", "2026-05-25"}
	input := []uint64{40_000, 30_000, 20_000, 10_000}
	prepare := func(ctx context.Context) (Prepared, error) {
		p, err := queryTestPrepare(db, "port-lazy", 3, 0)(ctx)
		if err != nil {
			return p, err
		}
		p.Timezone, err = time.LoadLocation("Asia/Shanghai")
		p.TZLabel = "Asia/Shanghai"
		for i, day := range days {
			p.RollupSelection.Contributions = append(p.RollupSelection.Contributions, aggregate.RollupContribution{
				Day: day, SourceTZ: "Asia/Shanghai", App: model.ClaudeCode, Model: "synthetic-model", Source: "ccs",
				Tokens: model.TokenCounts{Input: input[i]}, Requests: input[i] / 1000,
			})
		}
		return p, err
	}
	newQuery := func() QueryHandle {
		t.Helper()
		h, err := m.Begin(ctx, prepare)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Release(h.QueryID) })
		return h
	}
	priced := func(h QueryHandle, want ...string) {
		t.Helper()
		if err := m.WithSnapshot(h.QueryID, func(s *Snapshot) error {
			var got []string
			for i := range s.drill {
				r := &s.drill[i]
				r.mu.Lock()
				if r.costComputed {
					got = append(got, r.key.day)
				}
				r.mu.Unlock()
			}
			if !slices.Equal(got, want) {
				t.Fatalf("priced rows = %v want %v", got, want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	page := func(h QueryHandle, limit int, cursor *string) []EventRow {
		t.Helper()
		p, err := m.Events(ctx, h.QueryID, EventFilter{Limit: &limit, Before: cursor})
		if err != nil || p.Total != 7 {
			t.Fatalf("limit %d page %+v %v", limit, p, err)
		}
		return p.Rows
	}
	a := newQuery()
	priced(a)
	for _, limit := range []int{2, 3} {
		rows := page(a, limit, nil)
		if len(rows) != limit || slices.ContainsFunc(rows, func(r EventRow) bool { return r.Rollup != nil }) {
			t.Fatalf("native-only first page %+v", rows)
		}
		priced(a)
	}
	native := page(a, 3, nil)
	cursor := native[2].Cursor
	cross := page(a, 2, &cursor)
	if len(cross) != 2 || cross[0].TS != days[0] || cross[1].TS != days[1] {
		t.Fatalf("native-to-rollup boundary %+v", cross)
	}
	priced(a, days[:2]...)
	var dfp string
	if err := m.WithSnapshot(a.QueryID, func(s *Snapshot) error {
		// The only writer to these prices is the initial immutable prepare.
		// A test-only poison pill on already cached rows makes a second cost
		// computation observable without a production instrumentation hook.
		for _, i := range s.drill[0].contributions {
			s.prepared.RollupSelection.Contributions[i].Tokens.Input = 10_000_000_000
		}
		var c pageCursor
		if err := json.Unmarshal([]byte(cross[1].Cursor), &c); err != nil {
			return err
		}
		dfp = c.Drill
		if pos, err := s.locate(cross[1].Cursor, dfp); err != nil || pos != 4 {
			t.Fatalf("rollup cursor lookup %d %v", pos, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	priced(a, days[:2]...)
	if again := page(a, 2, &cursor); !reflect.DeepEqual(cross, again) {
		t.Fatalf("same view re-priced a cached day: %+v -> %+v", cross, again)
	}
	if rows := page(a, 1, &cross[1].Cursor); len(rows) != 1 || rows[0].TS != days[2] {
		t.Fatalf("rollup continuation %+v", rows)
	}
	priced(a, days[:3]...)

	b := newQuery()
	var next, oldEventCursor *string
	var walked []EventRow
	for i, ts := range append([]string{"2026-05-29 11:00:00", "2026-05-29 10:00:00", "2026-05-29 09:00:00"}, days...) {
		rows := page(b, 1, next)
		if len(rows) != 1 || rows[0].TS != ts || (rows[0].Rollup != nil) != (i >= 3) {
			t.Fatalf("one-row walk step %d %+v wanted %s", i, rows, ts)
		}
		walked = append(walked, rows[0])
		next = &rows[0].Cursor
		priced(b, days[:max(0, i-2)]...)
		if i == 2 {
			oldEventCursor = next
		}
	}
	if tail := page(b, 1, next); len(tail) != 0 {
		t.Fatalf("walk after final cursor %+v", tail)
	}
	if rows := page(b, 1, oldEventCursor); len(rows) != 1 || rows[0].TS != days[0] {
		t.Fatalf("ordinary event cursor without kind or ridx did not enter rollup %v", rows)
	}
	if _, err := m.Events(ctx, a.QueryID, EventFilter{Before: next}); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("foreign cursor did not expire %v", err)
	}
	if full := page(b, 100, nil); !reflect.DeepEqual(walked, full) {
		t.Fatalf("cached one-row walk differs from whole page")
	}
	c := newQuery()
	fresh := page(c, 100, nil)
	priced(c, days...)
	var total decimal.Decimal
	for i, row := range fresh[3:] {
		if row.CostUSD == nil || !reflect.DeepEqual(row.CostUSD, walked[i+3].CostUSD) || row.TS != days[i] {
			t.Fatalf("rollup projection %+v, wanted stable day and exact fee", row)
		}
		var err error
		total, err = total.CheckedAdd(*row.CostUSD)
		if err != nil {
			t.Fatal(err)
		}
	}
	if total.String() != "0.3" {
		t.Fatalf("rollup pages diverge from exact aggregate 100000 * 3 / 1M: %s", total)
	}
}
