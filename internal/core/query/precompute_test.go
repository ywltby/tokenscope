package query

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestPrecomputeColdReadAndSwitchGroups(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	at := time.Date(2026, 11, 1, 23, 59, 59, 0, time.UTC)
	var writes []history.EventWrite
	for i := range summaryBlock + 400 {
		modelName, app := "synthetic-model", model.ClaudeCode
		if i%5 == 0 {
			modelName = "unknown-price"
		}
		if i%3 == 0 {
			app = model.WorkBuddy
		}
		rec, project := fmt.Sprint(i%7), fmt.Sprint(i%9)
		// An equal timestamp spanning a SQL page and a summary boundary.
		ts := at.Add(time.Duration(i/300) * time.Second)
		writes = append(writes, history.EventWrite{App: app, EventKey: fmt.Sprint(i), TS: ts, ObservedAt: ts,
			ModelRaw: modelName, ModelIdentity: modelName, RecordID: &rec, ProjectKey: &project,
			Precedence: history.NativeLog, Tokens: model.TokenCounts{Input: uint64(i + 1), Output: uint64(i % 12)}})
	}
	if _, err := db.WriteCollected(ctx, writes, nil); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Config{PrecomputeGroups: true})
	defer m.Close()
	var last string
	for i, by := range []aggregate.GroupBy{aggregate.ByModel, aggregate.ByProject, aggregate.ByAgent, aggregate.ByDay, aggregate.ByModel} {
		start := func(manager *Manager, prefetch bool) *Snapshot {
			t.Helper()
			h, err := manager.Begin(ctx, func(ctx context.Context) (Prepared, error) {
				p, err := queryTestPrepare(db, "p", 3, 0)(ctx)
				p.By, p.PrefetchSummary = by, prefetch
				return p, err
			})
			if err != nil {
				t.Fatal(err)
			}
			return manager.sessions[h.QueryID]
		}
		s := start(m, true)
		if len(s.parts) == 0 || s.parts[len(s.parts)-1].first+s.parts[len(s.parts)-1].count != len(writes) {
			t.Fatalf("step %d: %s needs a second complete read", i, by)
		}
		if last != "" {
			if s.id == last || &s.rows[0] != &m.sessions[last].rows[0] {
				t.Fatal("expected separate handle with shared immutable index")
			}
			m.Release(last)
		}
		got, err := s.Aggregate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cold := NewManager(Config{})
		ref := start(cold, false)
		state := aggregate.NewState(by, ref.Timezone(), ref.Pricing())
		if err := ref.ForEachSummary(ctx, state.PushEvent); err != nil {
			t.Fatal(err)
		}
		want, err := state.Finish()
		if err != nil || !reflect.DeepEqual(s.rows, ref.rows) || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(s.details.groups, ref.details.groups) {
			t.Fatalf("%s: cached rows, drill or totals differ from full query: %v", by, err)
		}
		cold.Close()
		if i == 0 {
			<-m.WarmGroups(ctx, s.id)
		}
		last = s.id
	}
	if !m.Release(last) || m.RetainedBytes() != 0 {
		t.Fatal("group cache leaked after release")
	}
}

func TestPrecomputeRechecksRollupCoverage(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	ts := time.Date(2026, 11, 1, 1, 0, 0, 0, time.UTC)
	queryTestWrite(t, db, "one", "one", ts)
	m := NewManager(Config{})
	defer m.Close()
	calls := 0
	check := func(by aggregate.GroupBy, revision string, reusable, covered bool, expectedCalls int, want uint64) {
		t.Helper()
		h, err := m.Begin(ctx, func(ctx context.Context) (Prepared, error) {
			p, err := queryTestPrepare(db, revision, 1, 0)(ctx)
			p.By = by
			p.ReuseRollups = reusable
			p.SelectRollups = func() (aggregate.RollupSelection, error) {
				calls++
				if !covered {
					return aggregate.RollupSelection{}, nil
				}
				return aggregate.RollupSelection{
					CoveredDetail: []aggregate.CoveredBucket{{Day: "2026-11-01", SourceTZ: "UTC", App: model.ClaudeCode, ModelIdentity: p.Pricing.CanonicalModelIdentity("synthetic-model")}},
					Contributions: []aggregate.RollupContribution{{Day: "2026-11-01", SourceTZ: "UTC", App: model.ClaudeCode, Model: "synthetic-model", Requests: 7}},
				}, nil
			}
			return p, err
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := m.sessions[h.QueryID].Aggregate(ctx)
		if err != nil || got.Totals.Requests != want || calls != expectedCalls {
			t.Fatalf("%s requests=%d selections=%d err=%v", by, got.Totals.Requests, calls, err)
		}
		<-m.WarmGroups(ctx, h.QueryID)
	}
	check(aggregate.ByModel, "p", true, true, 1, 7)
	check(aggregate.ByDay, "p", true, true, 1, 7)
	check(aggregate.ByProject, "new", true, true, 2, 7)
	check(aggregate.ByDay, "new", false, false, 3, 1)
	check(aggregate.ByModel, "new", true, true, 4, 7)
	queryTestWrite(t, db, "two", "two", ts.Add(24*time.Hour))
	check(aggregate.ByAgent, "new", true, true, 5, 8)
}

func TestPrecomputeBackgroundLifecycle(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	ts := time.Date(2026, 11, 1, 22, 0, 0, 0, time.UTC)
	queryTestWrite(t, db, "one", "one", ts)
	now := ts
	m := NewManager(Config{Clock: func() time.Time { return now }})
	defer m.Close()
	begin := func(manager *Manager, by aggregate.GroupBy) *Snapshot {
		h, err := manager.Begin(ctx, func(ctx context.Context) (Prepared, error) {
			p, err := queryTestPrepare(db, "p", 1, 0)(ctx)
			p.By, p.PrefetchSummary = by, true
			return p, err
		})
		if err != nil {
			t.Fatal(err)
		}
		return manager.sessions[h.QueryID]
	}
	first := begin(m, aggregate.ByDay)
	base := m.RetainedBytes()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	<-m.WarmGroups(canceled, first.id)
	if m.RetainedBytes() != base {
		t.Fatal("canceled work was charged")
	}
	now = ts.Add(IdleTTL - time.Second)
	<-m.WarmGroups(ctx, first.id)
	if m.RetainedBytes() <= base {
		t.Fatal("other groups not charged")
	}
	now = ts.Add(IdleTTL)
	<-m.WarmGroups(ctx, first.id)
	if m.RetainedBytes() != 0 {
		t.Fatal("background access extended an expired session")
	}

	limited := NewManager(Config{BudgetBytes: base + 16})
	defer limited.Close()
	s := begin(limited, aggregate.ByDay)
	<-limited.WarmGroups(ctx, s.id)
	if limited.RetainedBytes() > base+16 {
		t.Fatal("background cache exceeded quota")
	}
	// Query on a budget too small to retain both sessions.
	replacement := begin(limited, aggregate.ByModel)
	got, err := replacement.Aggregate(ctx)
	if err != nil || got.Totals.Requests != 1 {
		t.Fatalf("fallback: %v", err)
	}
	for i := range 12 {
		done := limited.WarmGroups(ctx, replacement.id)
		replacement = begin(limited, dimensions[i%len(dimensions)])
		if _, err := replacement.Aggregate(ctx); err != nil {
			t.Fatal(err)
		}
		<-done
	}

	for i := range 8 {
		s := begin(m, dimensions[i%len(dimensions)])
		if _, err := s.Aggregate(ctx); err != nil {
			t.Fatal(err)
		}
		done := m.WarmGroups(ctx, s.id)
		if !m.Release(s.id) {
			t.Fatal("lost active foreground query")
		}
		<-done
		if m.RetainedBytes() != 0 {
			t.Fatal("release leaked warm results")
		}
	}
	s = begin(m, aggregate.ByAgent)
	done := m.WarmGroups(ctx, s.id)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	default:
		t.Fatal("close left a running job")
	}
	if m.RetainedBytes() != 0 {
		t.Fatal("shutdown leaked a query")
	}
}
