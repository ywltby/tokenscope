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
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func TestDisabledAppsStayExcludedAcrossIncrementalRefreshAndDrill(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	ts := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	queryTestWrite(t, db, "visible", "a", ts)
	m := NewManager(Config{})
	defer m.Close()
	var last string
	check := func(hidden bool, want uint64) {
		t.Helper()
		h, err := m.Begin(ctx, func(ctx context.Context) (Prepared, error) {
			p, err := queryTestPrepare(db, "same", 1, 0)(ctx)
			p.By = aggregate.ByModel
			p.DisabledApps.Set(model.Codex, hidden)
			return p, err
		})
		if err != nil {
			t.Fatal(err)
		}
		if last != "" {
			m.Release(last)
		}
		last = h.QueryID
		g, err := m.sessions[last].Aggregate(ctx)
		if err != nil || g.Totals.Requests != want || g.Totals.CostUSD.String() != fmt.Sprint(want) || len(g.DataGroups()) != 1 {
			t.Fatalf("hidden=%t total=%+v err=%v", hidden, g.Totals, err)
		}
		key := g.DataGroups()[0].Key
		page, err := m.Events(ctx, last, EventFilter{Model: &key})
		if err != nil || page.Total != want || len(page.Rows) != int(want) {
			t.Fatalf("drill=%+v err=%v", page, err)
		}
		for _, r := range page.Rows {
			if hidden && r.Agent == model.Codex {
				t.Fatal("hidden row leaked into drill")
			}
		}
	}
	check(true, 1)
	if _, err := db.WriteCollected(ctx, []history.EventWrite{{
		App: model.Codex, EventKey: "hidden", TS: ts, ObservedAt: ts, ModelRaw: "synthetic-model", ModelIdentity: "syntheticmodel",
		Tokens: model.TokenCounts{Input: 1_000_000}, Precedence: history.NativeLog,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	check(true, 1)
	queryTestWrite(t, db, "visible2", "b", ts)
	check(true, 2)
	check(false, 3)
}

func TestQoderRequestPagesAcrossTiesAndRefresh(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	ts := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	queryTestWrite(t, db, "ordinary", "older", ts.Add(-time.Second))
	m := NewManager(Config{})
	defer m.Close()
	begin := func() string {
		h, err := m.Begin(ctx, func(ctx context.Context) (Prepared, error) {
			p, err := queryTestPrepare(db, "test", 1, 0)(ctx)
			p.By, p.PrefetchSummary, p.CacheDashboard = aggregate.ByModel, true, true
			return p, err
		})
		if err != nil {
			t.Fatal(err)
		}
		return h.QueryID
	}
	previous := begin()
	const n = 2*pageBatch + 3
	rows := make([]model.SessionRequest, n)
	visible := 1 // The final request has a complete breakdown.
	for i := range rows[:n-1] {
		rows[i] = model.SessionRequest{TS: ts, Model: "auto"}
		if i%5 != 0 {
			rows[i].Prompt = 1
			visible++
		}
	}
	rows[n-1] = model.SessionRequest{TS: ts, Model: "dfmodel", Known: true, Input: 10, Output: 2}
	total := model.TokenCounts{Input: 600, CacheRead: 40, Output: 12}
	usage, err := model.NewSessionUsage(rows, total)
	if err != nil {
		t.Fatal(err)
	}
	e := model.UsageEvent{Agent: model.QoderCN, SessionID: "sample", RecordID: "s0", SourcePath: "fixture"}
	scheme, identity, _ := e.NativeIdentity()
	_, err = db.WriteCollected(ctx, []history.EventWrite{{
		App: e.Agent, EventKey: e.NativeSourceKey(), TS: ts, ObservedAt: ts, ModelRaw: "auto\ndfmodel", ModelIdentity: "raw", ModelMissing: true,
		SessionID: &e.SessionID, RecordID: &e.RecordID, Tokens: total, ObservedRequests: n, RequestUsage: usage.Encode(), Precedence: history.NativeLog,
		Aliases: []history.EventAlias{{App: e.Agent, Scheme: scheme, Value: identity}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := begin()
	m.Release(previous)
	check := func(id string, filter EventFilter, want int) {
		t.Helper()
		size := 173
		filter.Limit = &size
		seen := map[string]bool{}
		for len(seen) < want {
			page, err := m.Events(ctx, id, filter)
			if err != nil || int(page.Total) != want || len(page.Rows) != min(size, want-len(seen)) {
				t.Fatalf("page at %d: total=%d rows=%d err=%v", len(seen), page.Total, len(page.Rows), err)
			}
			for _, r := range page.Rows {
				if r.Agent == model.QoderCN && r.Model == "auto" && (!r.PartialUsage || r.Prompt != 1 ||
					r.ObservedRequests != 1 || !r.Output.IsZero() || r.CostUSD != nil || r.CostBreakdown != nil) {
					t.Fatalf("wrong input-only row: %+v", r)
				}
				if seen[r.RowID] || r.Cursor == "" || filter.Model != nil && r.Model != "auto" {
					t.Fatalf("duplicate or incorrectly filtered row: %+v", r)
				}
				seen[r.RowID] = true
			}
			filter.Before = &page.Rows[len(page.Rows)-1].Cursor
		}
	}
	check(id, EventFilter{}, visible+1)
	var observed int64
	err = m.sessions[id].ForEachSummary(ctx, func(e model.UsageEvent) error {
		if e.Agent == model.QoderCN {
			observed += e.ObservedRequests
		}
		return nil
	})
	if err != nil || observed != n {
		t.Fatalf("summary stream counted %d requests, want %d: %v", observed, n, err)
	}
	result, err := m.sessions[id].Aggregate(ctx)
	if err != nil || result.Totals.Requests != n+1 || result.Totals.Tokens.Total().String() != "1000652" {
		t.Fatal(result.Totals, err)
	}
	var filtered bool
	for _, g := range result.DataGroups() {
		if g.Label != nil && *g.Label == "auto" {
			if g.Requests != n-1 {
				t.Fatalf("auto requests = %d, want %d", g.Requests, n-1)
			}
			check(id, EventFilter{Model: &g.Key}, visible-1)
			filtered = true
		}
	}
	if !filtered {
		t.Fatal("missing auto group")
	}
	queryTestWrite(t, db, "ordinary2", "newer", ts.Add(time.Second))
	check(begin(), EventFilter{}, visible+2)
	check(id, EventFilter{}, visible+1)
}

func TestRefreshKeepsFreshSessionWithoutRebuildingIdenticalRows(t *testing.T) {
	ctx := t.Context()
	db := queryTestDB(t)
	ts := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	queryTestWrite(t, db, "a", "a", ts)
	queryTestWrite(t, db, "b", "b", ts)
	m := NewManager(Config{})
	defer m.Close()
	begin := func() QueryHandle {
		h, err := m.Begin(ctx, queryTestPrepare(db, "p1", 1, 0))
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	first := begin()
	limit := 1
	p, err := m.Events(ctx, first.QueryID, EventFilter{Limit: &limit})
	if err != nil {
		t.Fatal(err)
	}
	next := begin()
	if next.QueryID == first.QueryID {
		t.Fatal("refresh reused a cursor namespace")
	}
	if _, err = m.Events(ctx, next.QueryID, EventFilter{Before: &p.Rows[0].Cursor}); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("foreign cursor: %v", err)
	}
	if &m.sessions[first.QueryID].rows[0] != &m.sessions[next.QueryID].rows[0] {
		t.Fatal("unchanged history rebuilt the entire row index")
	}
}

func TestRefreshReusesOnlyContiguousRunsAndRebasesDrill(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	start := time.Date(2026, 11, 1, 23, 30, 0, 0, time.UTC)
	const count = summaryBlock + summaryBlock/2
	writes := make([]history.EventWrite, count)
	for i := range writes {
		key := fmt.Sprintf("fact-%05d", i)
		raw := "synthetic-model"
		if i%5 == 0 {
			raw = "unpriced"
		}
		at := start.Add(time.Duration(i) * time.Second)
		app := model.ClaudeCode
		if i%3 == 0 {
			app = model.WorkBuddy
		}
		writes[i] = history.EventWrite{EventKey: key, RecordID: &key, App: app, TS: at, ObservedAt: at,
			ModelRaw: raw, ModelIdentity: raw, Tokens: model.TokenCounts{Input: uint64(i + 1)}, Precedence: history.NativeLog}
	}
	if _, err := db.WriteCollected(ctx, writes, nil); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Config{})
	defer m.Close()
	begin := func() *Snapshot {
		h, err := m.Begin(ctx, func(ctx context.Context) (Prepared, error) {
			p, err := queryTestPrepare(db, "p", 3, 0)(ctx)
			p.By = aggregate.ByModel
			return p, err
		})
		if err != nil {
			t.Fatal(err)
		}
		return m.sessions[h.QueryID]
	}
	first := begin()
	if _, err := first.Aggregate(ctx); err != nil {
		t.Fatal(err)
	}
	queryTestWrite(t, db, "late", "late", start.Add((count-20)*time.Second+time.Nanosecond))
	next := begin()
	if len(next.parts) != 1 || next.parts[0].first != summaryBlock+1 || next.parts[0].count != count-summaryBlock {
		t.Fatalf("expected one shifted complete run, got %d", len(next.parts))
	}
	if !m.Release(first.id) {
		t.Fatal("old query missing")
	}
	got, err := next.Aggregate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ref := aggregate.NewState(aggregate.ByModel, next.Timezone(), next.Pricing())
	if err := next.ForEachSummary(ctx, ref.PushEvent); err != nil {
		t.Fatal(err)
	}
	want, err := ref.Finish()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("partial sums differ from streamed results: %v", err)
	}
	key := next.Pricing().UsageModelKey(model.ClaudeCode, "synthetic-model", false)
	positions, ok := next.detailPositions(&key, nil, nil)
	if !ok || len(positions) != count+1-(count+4)/5 {
		t.Fatal("missing rebased model index")
	}
	limit := 171
	filter := EventFilter{Model: &key, Limit: &limit}
	for seen := 0; seen < len(positions); {
		page, err := m.Events(ctx, next.id, filter)
		if err != nil || int(page.Total) != len(positions) || len(page.Rows) == 0 {
			t.Fatalf("drill at %d: %v", seen, err)
		}
		for _, row := range page.Rows {
			if row.RecordID != next.rows[positions[seen]].RecordID || row.Model != "synthetic-model" {
				t.Fatalf("wrong filtered event at %d", seen)
			}
			seen++
		}
		filter.Before = &page.Rows[len(page.Rows)-1].Cursor
	}
	if !m.Release(next.id) || m.RetainedBytes() != 0 {
		t.Fatal("refresh data remained charged after release")
	}
}

func TestRefreshRangeCoverageAndConcurrentBudget(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	ts := time.Date(2026, 11, 1, 22, 0, 0, 0, time.UTC)
	queryTestWrite(t, db, "now", "now", ts)
	queryTestWrite(t, db, "future", "future", ts.Add(time.Hour))
	m := NewManager(Config{})
	defer m.Close()
	prepare := func(ctx context.Context) (Prepared, error) {
		p, err := queryTestPrepare(db, "p", 1, 0)(ctx)
		p.By = aggregate.ByDay
		return p, err
	}
	begin := func(edit func(*Prepared)) *Snapshot {
		h, err := m.Begin(ctx, func(ctx context.Context) (Prepared, error) {
			p, err := prepare(ctx)
			edit(&p)
			return p, err
		})
		if err != nil {
			t.Fatal(err)
		}
		return m.sessions[h.QueryID]
	}
	plain := begin(func(*Prepared) {})
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := plain.Aggregate(cancelCtx); !errors.Is(err, context.Canceled) || len(plain.parts) > 0 {
		t.Fatal("canceled results published")
	}
	base := m.RetainedBytes()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			got, err := plain.Aggregate(ctx)
			if err != nil || got.Totals.Requests != 2 {
				t.Errorf("concurrent summary: %v", err)
			}
		})
	}
	wg.Wait()
	if len(plain.parts) != 1 || m.RetainedBytes() <= base {
		t.Fatal("summary not charged")
	}
	check := func(s *Snapshot, n uint64, day string) {
		t.Helper()
		got, err := s.Aggregate(ctx)
		if err != nil || got.Totals.Requests != n || len(got.DataGroups()) == 0 || got.Groups[0].Key != day {
			t.Fatalf("wanted %d requests on %s, got %+v, err=%v", n, day, got, err)
		}
	}
	check(begin(func(p *Prepared) {
		p.Timezone = time.FixedZone("UTC", 3*3600)
	}), 2, "2026-11-02")
	check(begin(func(p *Prepared) {
		p.Timezone = time.FixedZone("UTC", 3*3600)
		p.RollupSelection.CoveredDetail = []aggregate.CoveredBucket{{Day: "2026-11-01", SourceTZ: "UTC", App: model.ClaudeCode, ModelIdentity: p.Pricing.CanonicalModelIdentity("synthetic-model")}}
		p.RollupSelection.Contributions = []aggregate.RollupContribution{{Day: "2026-11-01", App: model.ClaudeCode, Model: "synthetic-model", Requests: 9}}
	}), 9, "2026-11-01")
	for i := range 2 {
		check(begin(func(p *Prepared) {
			days := uint32(1)
			p.AsOf = ts.Add(time.Duration(i) * time.Hour)
			var err error
			p.Range, err = timeutil.ResolveQueryRange(timeutil.QueryRangeOptions{Days: &days}, p.AsOf, p.Timezone)
			if err != nil {
				t.Fatal(err)
			}
		}), uint64(i+1), "2026-11-01")
	}
	small := NewManager(Config{BudgetBytes: base + 16})
	defer small.Close()
	h, err := small.Begin(ctx, prepare)
	if err != nil {
		t.Fatal(err)
	}
	s := small.sessions[h.QueryID]
	check(s, 2, "2026-11-01")
	if len(s.parts) > 0 || small.RetainedBytes() > base+16 {
		t.Fatal("optional cache exceeded query quota")
	}
}

func TestRefreshMatchesFullQueryAfterInsertOrRegroup(t *testing.T) {
	ctx := t.Context()
	db := queryTestDB(t)
	ts := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	queryTestWrite(t, db, "a", "tie", ts)
	queryTestWrite(t, db, "b", "tie", ts)
	m := NewManager(Config{})
	defer m.Close()
	run := func(manager *Manager, by aggregate.GroupBy, revision string) (QueryHandle, aggregate.Aggregated) {
		h, err := manager.Begin(ctx, func(ctx context.Context) (Prepared, error) {
			rate := uint64(1)
			if revision != "p" {
				rate = 7
			}
			p, err := queryTestPrepare(db, revision, rate, 0)(ctx)
			p.By = by
			return p, err
		})
		if err != nil {
			t.Fatal(err)
		}
		var result aggregate.Aggregated
		err = manager.WithSnapshot(h.QueryID, func(s *Snapshot) error {
			if manager == m {
				result, err = s.Aggregate(ctx)
				return err
			}
			a := aggregate.NewState(by, s.Timezone(), s.Pricing())
			if err := s.ForEachSummary(ctx, a.PushEvent); err != nil {
				return err
			}
			result, err = a.Finish()
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return h, result
	}
	original, _ := run(m, aggregate.ByModel, "p")
	prev := original
	for _, step := range []struct {
		name     string
		by       aggregate.GroupBy
		revision string
	}{
		{"same", aggregate.ByModel, "p"}, {"newest", aggregate.ByModel, "p"}, {"late", aggregate.ByModel, "p"},
		{"tie", aggregate.ByModel, "p"}, {"regroup", aggregate.ByDay, "p"}, {"price", aggregate.ByDay, "other"},
	} {
		switch step.name {
		case "newest":
			queryTestWrite(t, db, "new", "z", ts.Add(time.Minute))
		case "late":
			queryTestWrite(t, db, "old", "q", ts.Add(-time.Minute))
		case "tie":
			queryTestWrite(t, db, "same", "tie", ts)
		}
		h, got := run(m, step.by, step.revision)
		cur, old := m.sessions[h.QueryID], m.sessions[prev.QueryID]
		if h.Generation != prev.Generation {
			added, ok, err := cur.prepared.Read.AddedRows(ctx, old.prepared.Read, prev.Generation, h.Generation, history.QueryApps{})
			if err != nil || !ok || len(added) != 1 {
				t.Fatalf("%s: missing insert evidence, %v, %v", step.name, ok, err)
			}
		}
		if step.name == "same" && (len(cur.parts) == 0 || &cur.parts[0].index[0] != &old.parts[0].index[0]) {
			t.Fatal("unchanged group was rebuilt")
		}
		prev = h
		cold := NewManager(Config{})
		full, want := run(cold, step.by, step.revision)
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(m.sessions[h.QueryID].rows, cold.sessions[full.QueryID].rows) {
			t.Fatalf("%s: refresh differs from full query", step.name)
		}
		modelKey := m.sessions[h.QueryID].Pricing().UsageModelKey(model.ClaudeCode, "synthetic-model", false)
		for _, f := range []EventFilter{{}, {Model: &modelKey}} {
			page, err := m.Events(ctx, h.QueryID, f)
			if err != nil || page.Total != got.Totals.Requests || len(page.Rows) != int(page.Total) {
				t.Fatalf("%s: events=%d, err=%v", step.name, page.Total, err)
			}
		}
		cold.Close()
	}
	p, err := m.Events(ctx, original.QueryID, EventFilter{})
	if err != nil || p.Total != 2 {
		t.Fatalf("old snapshot changed: %v, %d", err, p.Total)
	}
}
