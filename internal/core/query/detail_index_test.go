package query

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestSummaryIndexMatchesFrozenScanAndRespectsBudget(t *testing.T) {
	ctx := t.Context()
	db := queryTestDB(t)
	at := time.Date(2026, 8, 24, 17, 0, 0, 0, time.UTC)
	name, project, day, missing := "ox-alpha", "/demo", "2026-08-25", "absent"
	var writes []history.EventWrite
	for i := range 11 {
		raw, key, ts := name, "oxalpha", at
		if i%3 == 0 {
			raw, key, ts = "other", "other", at.Add(-24*time.Hour)
		}
		record := "tied"
		e := history.EventWrite{EventKey: fmt.Sprint(i), App: model.ClaudeCode, ModelRaw: raw, ModelIdentity: key, RecordID: &record, TS: ts, ObservedAt: ts, Tokens: model.TokenCounts{Input: 1}, Precedence: history.NativeLog}
		if i%2 == 0 {
			e.ProjectKey = &project
		}
		writes = append(writes, e)
	}
	if _, err := db.WriteCollected(ctx, writes, nil); err != nil {
		t.Fatal(err)
	}
	for _, by := range []aggregate.GroupBy{aggregate.ByModel, aggregate.ByProject, aggregate.ByDay} {
		t.Run(string(by), func(t *testing.T) {
			prepare := func(ctx context.Context) (Prepared, error) {
				p, err := queryTestPrepare(db, "p", 1, 0)(ctx)
				p.By = by
				p.Timezone = time.FixedZone("demo", 8*3600)
				p.RollupSelection.Contributions = []aggregate.RollupContribution{
					{Day: day, Model: name, Requests: 2, Tokens: model.TokenCounts{Input: 10}},
				}
				return p, err
			}
			m := NewManager(Config{})
			defer m.Close()
			h, err := m.Begin(ctx, prepare)
			if err != nil {
				t.Fatal(err)
			}
			one, zero := 1, 0
			unknown := model.UnknownProject
			pages := func() []EventList {
				var out []EventList
				for _, f := range []EventFilter{
					{Model: &name}, {Day: &day}, {Project: &project}, {Project: &unknown}, {Model: &missing},
					{Model: &name, Day: &day, Project: &project}, {Model: &name, Limit: &zero},
				} {
					if f.Limit == nil {
						f.Limit = &one
					}
					for range len(writes) + 3 {
						page, err := m.Events(ctx, h.QueryID, f)
						if err != nil {
							t.Fatal(err)
						}
						out = append(out, page)
						if len(page.Rows) == 0 {
							break
						}
						f.Before = &page.Rows[0].Cursor
					}
				}
				return out
			}
			before := pages()
			if before[0].Total != 8 {
				t.Fatalf("fixture lost tied records or rollup: %d", before[0].Total)
			}
			base := m.RetainedBytes()
			summarize := func(visit func(model.UsageEvent) error) error {
				return m.WithSnapshot(h.QueryID, func(s *Snapshot) error { return s.ForEachSummary(ctx, visit) })
			}
			abort := errors.New("abort")
			if err := summarize(func(model.UsageEvent) error { return abort }); !errors.Is(err, abort) || m.RetainedBytes() != base {
				t.Fatal("partial scan retained an index")
			}
			ok := func(model.UsageEvent) error { return nil }
			m.config.BudgetBytes = base
			if err := summarize(ok); err != nil || m.RetainedBytes() != base || !reflect.DeepEqual(before, pages()) {
				t.Fatal("index quota changed page results")
			}
			m.config.BudgetBytes = MaxRetainedQueryBytes
			var wg sync.WaitGroup
			for range 3 {
				wg.Go(func() {
					if err := summarize(ok); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			charged := m.RetainedBytes()
			if charged <= base {
				t.Fatal("summary did not retain a budgeted drill index")
			}
			if err := summarize(ok); err != nil || m.RetainedBytes() != charged {
				t.Fatal("repeated summary charged again")
			}
			if !reflect.DeepEqual(before, pages()) {
				t.Fatal("indexed results differ from scan")
			}
			if !m.Release(h.QueryID) || m.RetainedBytes() != 0 {
				t.Fatal("index reservation leaked")
			}
		})
	}
}
