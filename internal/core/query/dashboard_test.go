package query

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func TestDashboardResumeFirstPageBeforeIndex(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	at := time.Date(2026, 11, 2, 1, 0, 0, 0, time.UTC)
	var events []history.EventWrite
	for i := range summaryBlock + 35 {
		// One time and many equal record IDs straddle both page and block boundaries.
		rec := fmt.Sprint(i % 5)
		events = append(events, history.EventWrite{App: model.ClaudeCode, EventKey: fmt.Sprint(i), TS: at, ObservedAt: at,
			RecordID: &rec, ModelRaw: "synthetic-model", ModelIdentity: "syntheticmodel", Precedence: history.NativeLog,
			Tokens: model.TokenCounts{Input: uint64(i + 1)}})
	}
	if _, err := db.WriteCollected(ctx, events, nil); err != nil {
		t.Fatal(err)
	}
	open := func(rev string, change func(*Prepared)) (*Manager, *Snapshot) {
		t.Helper()
		m := NewManager(Config{PrecomputeGroups: true})
		t.Cleanup(func() { m.Close() })
		h, err := m.Begin(ctx, func(ctx context.Context) (Prepared, error) {
			p, err := queryTestPrepare(db, rev, 3, 0)(ctx)
			p.By, p.PrefetchSummary, p.CacheDashboard = aggregate.ByModel, true, true
			if change != nil {
				change(&p)
			}
			return p, err
		})
		if err != nil {
			t.Fatal(err)
		}
		return m, m.sessions[h.QueryID]
	}
	m, orig := open("p", nil)
	want, err := orig.Aggregate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	<-m.WarmGroups(ctx, orig.id)
	m.Close()
	m, s := open("p", nil)
	raw, err := s.prepared.Read.LoadDashboard(ctx, maxDashboardBytes)
	if err != nil || raw == "" || strings.Contains(raw, orig.id) {
		t.Fatalf("unexpected persisted dashboard: %v", err)
	}
	// A valid v6 checksum may describe two rows for the same free/paid model.
	// Exercise the upgrade path without changing any of the source facts.
	var old savedDashboard
	if err := json.Unmarshal([]byte(raw), &old); err != nil {
		t.Fatal(err)
	}
	p := &s.prepared
	count, highest, err := p.Read.DashboardExtent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal([]any{"dashboard-summary-v6", p.OpenCodeBalance, s.generation, count, highest, p.apps(), p.PricingRevision,
		p.TZLabel, p.Timezone.String(), p.RollupSelection, old.Rows, old.RecordBytes, old.Groups})
	if err != nil {
		t.Fatal(err)
	}
	old.Checksum = fmt.Sprintf("%x", sha256.Sum256(legacy))
	previous, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Aggregate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) || len(got.DataGroups()) != 1 {
		t.Fatal("cached summary disagrees with original")
	}
	page, err := m.Events(ctx, s.id, EventFilter{})
	if err != nil || page.Total != uint64(len(events)) || len(page.Rows) != 200 || len(s.rows) != 0 {
		t.Fatalf("first page requires full index: rows=%d total=%d err=%v", len(s.rows), page.Total, err)
	}
	for i, r := range page.Rows {
		if r.Input.String() != fmt.Sprint(orig.rows[i].ID) {
			t.Fatalf("first page position %d", i)
		}
	}
	second, err := m.Events(ctx, s.id, EventFilter{Before: &page.Rows[199].Cursor})
	if err != nil || len(second.Rows) != 200 || len(s.rows) != 0 {
		t.Fatalf("early continuation required the full index: %d %v", len(s.rows), err)
	}
	for i, r := range second.Rows {
		if r.Input.String() != fmt.Sprint(orig.rows[i+200].ID) {
			t.Fatalf("second page position %d", i)
		}
	}
	<-m.WarmGroups(ctx, s.id)
	next, err := m.Events(ctx, s.id, EventFilter{Before: &page.Rows[199].Cursor})
	if err != nil || len(s.rows) != len(events) || len(next.Rows) != 200 || next.Rows[0].Input.String() != fmt.Sprint(orig.rows[200].ID) {
		t.Fatalf("index transition: %v", err)
	}
	if next.Rows[199].Cursor != second.Rows[199].Cursor {
		t.Fatal("early page cursor changed after indexing")
	}
	if !m.Release(s.id) || m.RetainedBytes() != 0 {
		t.Fatal("resume retained a lease")
	}
	for _, invalid := range []string{
		string(previous),
		strings.Replace(raw, "syntheticmodel", "wrongmodel", 1),
		raw + strings.Repeat(" ", maxDashboardBytes),
	} {
		if err := db.SetMeta(ctx, "dashboard_summary", invalid); err != nil {
			t.Fatal(err)
		}
		other, st := open("p", nil)
		if !st.indexReady() || len(st.rows) != len(events) {
			t.Fatal("accepted damaged or oversized cache")
		}
		other.Close()
	}
	if err := db.SetMeta(ctx, "dashboard_summary", raw); err != nil {
		t.Fatal(err)
	}
	for _, by := range dimensions {
		other, st := open("p", func(p *Prepared) { p.By = by })
		got, err := st.Aggregate(ctx)
		if err != nil || len(st.rows) != 0 || got.By != by || got.Totals.Requests != want.Totals.Requests {
			t.Fatalf("immediate switch to %s required a full index: %d %v", by, len(st.rows), err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if st.ensureIndex(canceled) == nil || st.indexReady() {
			t.Fatal("published canceled index")
		}
		<-other.WarmGroups(ctx, st.id)
		full, err := st.Aggregate(ctx)
		cachedJSON, _ := json.Marshal(got)
		fullJSON, _ := json.Marshal(full)
		if err != nil || !st.indexReady() || string(cachedJSON) != string(fullJSON) {
			t.Fatalf("cached %s aggregation differs from full aggregation: %v", by, err)
		}
		other.Close()
	}
	for name, change := range map[string]func(*Prepared){
		"visibility": func(p *Prepared) { p.DisabledApps.Set(model.Codex, true) },
		"app":        func(p *Prepared) { v := model.ClaudeCode; p.Agent = &v },
		"zone":       func(p *Prepared) { p.TZLabel = "Shanghai"; p.Timezone = time.FixedZone("Shanghai", 28800) },
		"range": func(p *Prepared) {
			days := uint32(100)
			p.Range, _ = timeutil.ResolveQueryRange(timeutil.QueryRangeOptions{Days: &days}, p.AsOf, p.Timezone)
		},
		"coverage": func(p *Prepared) {
			p.RollupSelection.CoveredDetail = []aggregate.CoveredBucket{{App: model.ClaudeCode, Day: "2026-11-02", SourceTZ: "UTC", ModelIdentity: "syntheticmodel"}}
		},
		"disabled": func(p *Prepared) { p.CacheDashboard = false },
		"pricing":  nil,
	} {
		rev := "p"
		if name == "pricing" {
			rev = "p2"
		}
		other, st := open(rev, change)
		if len(st.rows) != len(events) {
			t.Fatalf("stale dashboard after %s", name)
		}
		other.Close()
	}
	m, s = open("p", nil)
	if len(s.rows) != 0 {
		t.Fatal("lost persisted result")
	}
	queryTestWrite(t, db, "new", "new", at.Add(time.Hour))
	// A delayed writer from the old generation must not restore the
	// invalidated result, even if the old read transaction remains open.
	if err := s.prepared.Read.StoreDashboard(ctx, s.generation, raw); err != nil {
		t.Fatal(err)
	}
	key := "syntheticmodel"
	done := m.WarmGroups(ctx, s.id)
	drill, err := m.Events(ctx, s.id, EventFilter{Model: &key})
	<-done
	if err != nil || drill.Total != uint64(len(events)) {
		t.Fatalf("early drill lost frozen view: %d %v", drill.Total, err)
	}
	m.Close()
	m, s = open("p", nil)
	if len(s.rows) != len(events)+1 {
		t.Fatal("stale generation")
	}
	if _, err := s.prepared.Read.LoadDashboard(ctx, maxDashboardBytes); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old dashboard retained after write: %v", err)
	}
	m.Close()
	// Synthetic imports can append rows without updating the generation.
	if err := db.SetMeta(ctx, "dashboard_summary", raw); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta(ctx, "generation", fmt.Sprint(orig.generation)); err != nil {
		t.Fatal(err)
	}
	m, s = open("p", nil)
	if len(s.rows) != len(events)+1 {
		t.Fatal("accepted changed facts at a matching generation")
	}
}
