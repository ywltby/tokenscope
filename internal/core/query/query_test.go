package query

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestConfirmedFreeTierSharesGroupAndDrillButKeepsOriginalPrices(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	const free, paid, group = "hy4-flash-free", "hy4flash", "tencent/hy4flash"
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	rows := []history.EventWrite{
		{App: model.WorkBuddy, ModelRaw: free, ModelIdentity: "hy4flashfree", TS: at, ObservedAt: at,
			EventKey: "free", Tokens: model.TokenCounts{Input: 3_000_000}, Precedence: history.NativeLog},
		{App: model.CodeBuddyCLI, ModelRaw: paid, ModelIdentity: paid, TS: at.Add(-time.Minute), ObservedAt: at,
			EventKey: "paid", Tokens: model.TokenCounts{Input: 1_000_000}, Precedence: history.NativeLog},
	}
	if _, err := db.WriteCollected(ctx, rows, nil); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Config{PrecomputeGroups: true})
	defer m.Close()
	h, err := m.Begin(ctx, func(ctx context.Context) (Prepared, error) {
		p, err := queryTestPrepare(db, "hy4", 1, 0)(ctx)
		if err != nil {
			return Prepared{}, err
		}
		p.By = aggregate.ByModel
		for _, rate := range []struct {
			id    string
			input uint64
		}{{free, 0}, {paid, 2}} {
			p.Pricing.AddEntry(pricing.Entry{Display: rate.id, Tier: pricing.TierExternal,
				Plan: pricing.PricePlan{Base: pricing.PriceRates{Input: pricing.FixedRate(decimal.FromUint64(rate.input))}}})
		}
		return p, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s := m.sessions[h.QueryID]
	if s.Pricing().CanonicalModelIdentity(free) == s.Pricing().CanonicalModelIdentity(paid) {
		t.Fatal("statistics changed CCS coverage")
	}
	summary, err := s.Aggregate(ctx)
	if err != nil || len(summary.DataGroups()) != 1 {
		t.Fatalf("expected one Hy4 flash group, got %d: %v", len(summary.DataGroups()), err)
	}
	g := summary.DataGroups()[0]
	if g.Key != group || g.Label == nil || *g.Label != "Hy4 flash" || g.Requests != 2 ||
		g.Tokens.Input.String() != "4000000" || g.CostUSD.String() != "2" || g.CostPartiallyUnknown ||
		summary.Totals.CostUSD.String() != "2" || summary.Totals.Requests != 2 {
		t.Fatalf("group=%+v totals=%+v", g, summary.Totals)
	}
	for _, key := range []string{"hy4flashfree", free, paid, group} {
		one := 1
		page, err := m.Events(ctx, h.QueryID, EventFilter{Model: &key, Limit: &one})
		if err != nil || page.Total != 2 || page.ModelKey != group || len(page.Rows) != 1 ||
			page.Rows[0].Agent != model.WorkBuddy || page.Rows[0].Model != free ||
			page.Rows[0].CostUSD == nil || !page.Rows[0].CostUSD.IsZero() {
			t.Fatalf("first page for %s: %+v %v", key, page, err)
		}
		next, err := m.Events(ctx, h.QueryID, EventFilter{Model: &g.Key, Before: &page.Rows[0].Cursor, Limit: &one})
		if err != nil || next.Total != 2 || len(next.Rows) != 1 || next.Rows[0].Agent != model.CodeBuddyCLI ||
			next.Rows[0].Model != paid || next.Rows[0].CostUSD == nil || next.Rows[0].CostUSD.String() != "2" {
			t.Fatalf("second page for %s: %+v %v", key, next, err)
		}
	}
}

func TestConfirmedFreeTierRollupKeepsSourceIDsAndCost(t *testing.T) {
	ctx, db := t.Context(), queryTestDB(t)
	m := NewManager(Config{})
	defer m.Close()
	ids := []string{"hy4-flash-free", "hy4flash"}
	h, err := m.Begin(ctx, func(ctx context.Context) (Prepared, error) {
		p, err := queryTestPrepare(db, "free-ccs", 1, 0)(ctx)
		if err != nil {
			return Prepared{}, err
		}
		p.By = aggregate.ByModel
		for i, raw := range ids {
			cost := decimal.FromUint64(uint64(i))
			p.RollupSelection.Contributions = append(p.RollupSelection.Contributions, aggregate.RollupContribution{
				Day: "2026-02-03", SourceTZ: "UTC", App: model.ClaudeCode, Model: raw, Source: "ccs",
				Tokens: model.TokenCounts{Input: 100}, Requests: 2, SourceCostUSD: &cost,
			})
		}
		return p, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	oldKey := "hy4flashfree"
	page, err := m.Events(ctx, h.QueryID, EventFilter{Model: &oldKey})
	if err != nil || page.Total != 1 || len(page.Rows) != 1 {
		t.Fatalf("expected one daily row: %+v %v", page, err)
	}
	row := page.Rows[0]
	if row.Model != "tencent/hy4flash" || row.Rollup == nil || row.Rollup.Label != "Hy4 flash" ||
		row.Rollup.Requests != 4 || !slices.Equal(row.Rollup.Models, ids) || row.CostUSD == nil || row.CostUSD.String() != "1" {
		t.Fatalf("rollup=%+v row=%+v", row.Rollup, row)
	}
}

func TestQueryBudgetMessagesMatchPinnedUnitsAndAdvice(t *testing.T) {
	for _, tc := range []struct {
		bytes uint64
		want  string
	}{
		{0, "0 字节"}, {1023, "1023 字节"}, {1024, "1.0 KiB（1024 字节）"},
		{1536, "1.5 KiB（1536 字节）"}, {1048576, "1.00 MiB（1048576 字节）"},
		{1572864, "1.50 MiB（1572864 字节）"},
	} {
		if got := displayQueryBytes(tc.bytes); got != tc.want {
			t.Errorf("displayQueryBytes(%d) = %q, want %q", tc.bytes, got, tc.want)
		}
	}
	oversize := singleSessionQuotaError(1536, 1000)
	if want := "查询保留数据 1.5 KiB（1536 字节）（约合 0.00 MiB）超出单会话预算 1000 字节：" +
		"可缩小时间范围后重试，或稍后重试等待闲置会话回收（不按要求截断数据）"; oversize.Error() != want || !errors.Is(oversize, ErrQueryBudget) {
		t.Fatalf("oversize = %v, want %s and ErrQueryBudget", oversize, want)
	}
	m := &Manager{config: Config{BudgetBytes: 2048}, used: 1536}
	busy := m.quotaError(1024)
	if want := "查询保留数据 2.5 KiB（2560 字节）（本次 1.0 KiB（1024 字节），已保留 1.5 KiB（1536 字节），" +
		"预算 2.0 KiB（2048 字节），约合 0.00244140625 MiB）：可减少同时进行的查询会话数，或稍后重试" +
		"（闲置会话超过 600 秒自动回收）；缩小时间范围或在设置中停用暂不采集的来源目录也能降低保留量"; busy.Error() != want || !errors.Is(busy, ErrQueryBudget) {
		t.Fatalf("busy = %v, want %s and ErrQueryBudget", busy, want)
	}
}

func TestQueryCostRequiresAnActuallyPricedBucket(t *testing.T) {
	db := queryTestDB(t)
	ts := time.Date(2026, 7, 17, 15, 2, 0, 0, time.UTC)
	output := pricing.FixedRate(decimal.FromUint64(2))
	zero := pricing.FixedRate(decimal.FromUint64(0))
	for _, tc := range []struct {
		key     string
		out     uint64
		rates   pricing.PriceRates
		cost    string
		unknown uint64
	}{
		{"unpriced", 0, pricing.PriceRates{Output: output}, "", 7},
		{"partial", 3, pricing.PriceRates{Output: output}, "0.000006", 7},
		{"free", 0, pricing.PriceRates{Input: zero}, "0", 0},
	} {
		w := history.EventWrite{EventKey: tc.key, RecordID: &tc.key, App: model.ClaudeCode, ModelRaw: tc.key, ModelIdentity: tc.key,
			TS: ts, ObservedAt: ts, Tokens: model.TokenCounts{Input: 7, Output: tc.out}, Precedence: history.NativeLog}
		if _, err := db.WriteCollected(t.Context(), []history.EventWrite{w}, nil); err != nil {
			t.Fatal(err)
		}
		m := NewManager(Config{})
		handle, err := m.Begin(t.Context(), func(ctx context.Context) (Prepared, error) {
			p, err := queryTestPrepare(db, "usage", 1, 0)(ctx)
			if err == nil {
				p.Pricing.AddEntry(pricing.Entry{Display: tc.key, Plan: pricing.PricePlan{Base: tc.rates}})
			}
			return p, err
		})
		if err != nil {
			t.Fatal(err)
		}
		page, err := m.Events(t.Context(), handle.QueryID, EventFilter{Model: &tc.key})
		if err != nil || len(page.Rows) != 1 {
			t.Fatalf("%s: %+v, %v", tc.key, page, err)
		}
		r := page.Rows[0]
		got := ""
		if r.CostUSD != nil {
			got = r.CostUSD.String()
		}
		if got != tc.cost || r.CostBreakdown == nil || r.CostBreakdown.Unknown.Input != tc.unknown ||
			len(r.CostBreakdown.Lines) == 0 || r.CostBreakdown.Matched == nil || r.Input.String() != "7" {
			t.Errorf("%s: quoted amount %q, want %q, breakdown %+v", tc.key, got, tc.cost, r.CostBreakdown)
		}
		if tc.cost == "" {
			raw, err := json.Marshal(r)
			if err != nil || !bytes.Contains(raw, []byte(`"cost_usd":null`)) {
				t.Errorf("unpriced amount must stay nullable: %s / %v", raw, err)
			}
		}
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	}
}

func TestQuerySnapshotsFreezeRowsPricesAndRejectForeignCursors(t *testing.T) {
	db := queryTestDB(t)
	ts := time.Date(2026, 2, 3, 4, 5, 6, 7, time.UTC)
	queryTestWrite(t, db, "first", "same", ts)
	queryTestWrite(t, db, "second", "same", ts)
	ctx, cancel := context.WithCancel(context.Background())
	m := NewManager(Config{})
	defer m.Close()
	q1, err := m.Begin(ctx, queryTestPrepare(db, "p1", 1, 0))
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^q[0-9a-f]{32}-[0-9]+-g[0-9]+$`).MatchString(q1.QueryID) {
		t.Fatalf("query namespace is not 128 bits: %q", q1.QueryID)
	}
	one := 1
	page, err := m.Events(context.Background(), q1.QueryID, EventFilter{Limit: &one})
	if err != nil || page.Total != 2 || len(page.Rows) != 1 || page.Rows[0].RowID != "event:1" ||
		page.Rows[0].CostUSD == nil || page.Rows[0].CostUSD.String() != "1" || page.PricingRevision != "p1" {
		t.Fatalf("first page %+v / %v", page, err)
	}
	cursor := page.Rows[0].Cursor
	queryTestWrite(t, db, "new", "higher", ts.Add(time.Second))
	q2, err := m.Begin(context.Background(), queryTestPrepare(db, "p2", 2, 0))
	if err != nil || q2.QueryID == q1.QueryID || q2.Generation <= q1.Generation {
		t.Fatalf("second begin %+v / %v", q2, err)
	}
	next, err := m.Events(context.Background(), q1.QueryID, EventFilter{Before: &cursor, Limit: &one})
	if err != nil || next.Total != 2 || len(next.Rows) != 1 || next.Rows[0].RowID != "event:2" ||
		next.Rows[0].CostUSD == nil || next.Rows[0].CostUSD.String() != "1" {
		t.Fatalf("frozen continuation %+v / %v", next, err)
	}
	if _, err := m.Events(context.Background(), q2.QueryID, EventFilter{Before: &cursor}); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("cross-session cursor should explicitly expire: %v", err)
	}
	project := "chosen"
	if _, err := m.Events(context.Background(), q1.QueryID, EventFilter{Before: &cursor, Project: &project}); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("foreign drill cursor should expire: %v", err)
	}
	zero := 0
	page, err = m.Events(context.Background(), q2.QueryID, EventFilter{Limit: &zero})
	if err != nil || page.Total != 3 || len(page.Rows) != 0 {
		t.Fatalf("explicit zero page still returned rows: %+v / %v", page, err)
	}
	if !m.Release(q1.QueryID) || m.Release(q1.QueryID) {
		t.Fatal("query release is not deterministic")
	}
	if _, err := m.Events(context.Background(), q1.QueryID, EventFilter{}); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("released query still found: %v", err)
	}
}

func TestQueryEqualTimestampTiesContinueAcrossSQLBatches(t *testing.T) {
	db := queryTestDB(t)
	ctx := context.Background()
	stamp := time.Date(2026, 2, 3, 4, 5, 6, 7, time.UTC)
	record := "synthetic-tied-record"
	const count = 2*pageBatch + 1
	events := make([]history.EventWrite, 0, count)
	for i := range count {
		events = append(events, history.EventWrite{
			EventKey: fmt.Sprintf("independent-tied-fact-%04d", i), TS: stamp, ObservedAt: stamp, RecordID: &record,
			App: model.ClaudeCode, ModelRaw: "synthetic-model", ModelIdentity: "syntheticmodel",
			Tokens: model.TokenCounts{Input: 3}, Precedence: history.NativeLog,
		})
	}
	if _, err := db.WriteCollected(ctx, events, nil); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Config{})
	defer m.Close()
	handle, err := m.Begin(ctx, queryTestPrepare(db, "frozen", 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	limit := pageBatch + 1
	filter := EventFilter{Limit: &limit}
	r := 0
	for lenPages := 0; lenPages < 3; lenPages++ {
		p, err := m.Events(ctx, handle.QueryID, filter)
		if err != nil || p.Total != count {
			t.Fatalf("tied page %d total=%d / %v", lenPages, p.Total, err)
		}
		for _, row := range p.Rows {
			r++
			if row.RowID != fmt.Sprintf("event:%d", r) {
				t.Fatalf("lost tie sequence at %d: %s", r, row.RowID)
			}
		}
		if len(p.Rows) == 0 {
			break
		}
		filter.Before = &p.Rows[len(p.Rows)-1].Cursor
	}
	if r != count {
		t.Fatalf("expected %d distinct tied events, read %d", count, r)
	}
}

func TestQueryQuotaHoldsBorrowedEvictedSnapshotsAndReleasesPrecisely(t *testing.T) {
	db := queryTestDB(t)
	// Both IDs must have the same byte length. A shared process sequence
	// can cross a decimal boundary (9 to 10) between the two snapshots.
	m := NewManager(Config{MaxActive: 1, Random: bytes.NewReader(make([]byte, 16))})
	defer m.Close()
	q1, err := m.Begin(context.Background(), queryTestPrepare(db, "p0", 1, 4096))
	if err != nil {
		t.Fatal(err)
	}
	initialCharge := m.RetainedBytes()
	var successor QueryHandle
	err = m.WithSnapshot(q1.QueryID, func(s *Snapshot) error {
		var err error
		successor, err = m.Begin(context.Background(), queryTestPrepare(db, "p0", 1, 4096))
		if err != nil {
			return err
		}
		if got := m.RetainedBytes(); got < initialCharge*2 {
			t.Fatalf("borrowed capacity victim lost its reservation: %d < %d", got, initialCharge*2)
		}
		return s.ForEachSummary(context.Background(), func(model.UsageEvent) error { return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.RetainedBytes(); got != initialCharge || !m.Release(successor.QueryID) || m.RetainedBytes() != 0 {
		t.Fatalf("final lease release accounting: after borrow=%d after detach=%d", got, m.RetainedBytes())
	}
}

func TestQueryRejectsOversizeBeforeEvictionAndExpiresIdleSessions(t *testing.T) {
	db := queryTestDB(t)
	setup := NewManager(Config{})
	q, err := setup.Begin(context.Background(), queryTestPrepare(db, "p0", 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	single := setup.RetainedBytes()
	setup.Release(q.QueryID)
	setup.Close()
	now := time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC)
	m := NewManager(Config{BudgetBytes: single + 128, Clock: func() time.Time { return now }})
	defer m.Close()
	q, err = m.Begin(context.Background(), queryTestPrepare(db, "p0", 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Begin(context.Background(), queryTestPrepare(db, "p0", 1, 4096)); !errors.Is(err, ErrQueryBudget) {
		t.Fatalf("single oversize snapshot accepted: %v", err)
	}
	if _, err := m.Events(context.Background(), q.QueryID, EventFilter{}); err != nil {
		t.Fatalf("oversize admission evicted a displayed session: %v", err)
	}
	now = now.Add(10 * time.Minute)
	if _, err := m.Events(context.Background(), q.QueryID, EventFilter{}); !errors.Is(err, ErrQueryExpired) || m.RetainedBytes() != 0 {
		t.Fatalf("expired session not reclaimed: %v / %d", err, m.RetainedBytes())
	}
}

func TestQueryEntropyFailurePrecedesPreparationAndCounterNeverWraps(t *testing.T) {
	m := NewManager(Config{Random: bytes.NewReader([]byte("insufficient"))})
	defer m.Close()
	calls := 0
	for range 2 {
		if _, err := m.Begin(context.Background(), func(context.Context) (Prepared, error) {
			calls++
			return Prepared{}, nil
		}); err == nil || calls != 0 {
			t.Fatalf("identity failure opened history: %v / %d", err, calls)
		}
	}
	m = NewManager(Config{Random: bytes.NewReader(make([]byte, 16))})
	defer m.Close()
	m.factory.sequence = ^uint64(0)
	if _, err := m.Begin(context.Background(), func(context.Context) (Prepared, error) {
		calls++
		return Prepared{}, nil
	}); err == nil || calls != 0 || m.factory.sequence != ^uint64(0) {
		t.Fatalf("exhausted sequence reused an identity: %v / %d / %d", err, calls, m.factory.sequence)
	}
}

func TestQueryPagesNativeAndMergedRollupRowsUsingOneFrozenSelection(t *testing.T) {
	db := queryTestDB(t)
	ctx := context.Background()
	ts := time.Date(2026, 2, 3, 4, 5, 6, 7, time.UTC)
	queryTestWrite(t, db, "event", "record", ts)
	m := NewManager(Config{})
	defer m.Close()
	source := decimal.FromUint64(2)
	prepare := func(ctx context.Context) (Prepared, error) {
		p, err := queryTestPrepare(db, "p", 1, 0)(ctx)
		p.RollupSelection = aggregate.RollupSelection{
			Contributions: []aggregate.RollupContribution{
				{Day: "2026-02-03", SourceTZ: "UTC", App: model.ClaudeCode, Model: "synthetic-model", Source: "ccs",
					Tokens: model.TokenCounts{Input: 1_000_000}, Requests: 2},
				{Day: "2026-02-03", SourceTZ: "UTC", App: model.ClaudeCode, Model: "synthetic-model", Source: "ccs",
					Tokens: model.TokenCounts{Output: 12}, Requests: 1, SourceCostUSD: &source},
				{Day: "2026-02-02", SourceTZ: "UTC", App: model.ClaudeCode, Model: "different", Source: "ccs",
					Tokens: model.TokenCounts{Input: 19}, Requests: 4},
			},
			CoveredDetail: []aggregate.CoveredBucket{{Day: "2026-02-03", SourceTZ: "UTC", App: model.ClaudeCode,
				ModelIdentity: p.Pricing.CanonicalModelIdentity("synthetic-model"), Since: &ts}},
		}
		return p, err
	}
	handle, err := m.Begin(ctx, prepare)
	if err != nil {
		t.Fatal(err)
	}
	one := 1
	filter := EventFilter{Limit: &one}
	p, err := m.Events(ctx, handle.QueryID, filter)
	if err != nil || p.Total != 3 || len(p.Rows) != 1 || p.Rows[0].Rollup != nil ||
		p.Rows[0].CoveredByRollup == nil || *p.Rows[0].CoveredByRollup != "2026-02-03" {
		t.Fatalf("event segment %+v / %v", p, err)
	}
	filter.Before = &p.Rows[0].Cursor
	p, err = m.Events(ctx, handle.QueryID, filter)
	if err != nil || p.Total != 3 || len(p.Rows) != 1 || p.Rows[0].CostUSD == nil || p.Rows[0].CostUSD.String() != "3" ||
		p.Rows[0].Rollup == nil || p.Rows[0].Rollup.Requests != 3 || p.Rows[0].Rollup.SourceCostState == nil ||
		*p.Rows[0].Rollup.SourceCostState != "partial" || p.Rows[0].TS != "2026-02-03" {
		t.Fatalf("mixed-source rollup segment %+v / %v", p, err)
	}
	filter.Before = &p.Rows[0].Cursor
	p, err = m.Events(ctx, handle.QueryID, filter)
	if err != nil || p.Total != 3 || len(p.Rows) != 1 || p.Rows[0].CostUSD != nil ||
		p.Rows[0].Rollup == nil || !p.Rows[0].Rollup.UnknownPricing || p.Rows[0].TS != "2026-02-02" {
		t.Fatalf("continuation inside rollup segment %+v / %v", p, err)
	}
	project := "another project"
	p, err = m.Events(ctx, handle.QueryID, EventFilter{Project: &project})
	if err != nil || p.Total != 0 || len(p.Rows) != 0 {
		t.Fatalf("rollup misattributed to a project %+v / %v", p, err)
	}
}

func TestQueryLazyDrillChargeIsAtomicAndQuotaFailureDoesNotCache(t *testing.T) {
	db := queryTestDB(t)
	ctx := context.Background()
	prepare := func(ctx context.Context) (Prepared, error) {
		p, err := queryTestPrepare(db, "price", 1, 0)(ctx)
		part := aggregate.RollupContribution{Day: "2026-02-03", SourceTZ: "UTC", App: model.ClaudeCode,
			Model: "unlisted", Source: "ccs", Tokens: model.TokenCounts{Input: ^uint64(0)}, Requests: 1}
		p.RollupSelection.Contributions = []aggregate.RollupContribution{part, part}
		return p, err
	}
	open := func(budget int) (*Manager, QueryHandle) {
		t.Helper()
		m := NewManager(Config{BudgetBytes: budget, Random: bytes.NewReader(make([]byte, 16))})
		t.Cleanup(func() {
			if err := m.Close(); err != nil {
				t.Error(err)
			}
		})
		handle, err := m.Begin(ctx, prepare)
		if err != nil {
			t.Fatal(err)
		}
		return m, handle
	}
	sample, sampleHandle := open(0)
	baseline := sample.RetainedBytes()
	sample.Release(sampleHandle.QueryID)

	tight, handle := open(baseline)
	zero := 0
	p, err := tight.Events(ctx, handle.QueryID, EventFilter{Limit: &zero})
	if err != nil || p.Total != 1 || len(p.Rows) != 0 || tight.RetainedBytes() != baseline {
		t.Fatalf("zero limit evaluated lazy prices: %+v / %v", p, err)
	}
	for i := 0; i < 2; i++ {
		_, err := tight.Events(ctx, handle.QueryID, EventFilter{})
		if !errors.Is(err, ErrQueryBudget) || tight.RetainedBytes() != baseline {
			t.Fatalf("attempt %d: refused lazy cache had side effects: %v / %d", i, err, tight.RetainedBytes())
		}
	}
	if !tight.Release(handle.QueryID) || tight.RetainedBytes() != 0 {
		t.Fatal("refused cache snapshot did not release its charge")
	}

	room, handle := open(baseline + 2048)
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			p, err := room.Events(ctx, handle.QueryID, EventFilter{})
			if err != nil || len(p.Rows) != 1 || p.Rows[0].Rollup == nil ||
				p.Rows[0].Rollup.UnknownTokens.Input.String() != "36893488147419103230" {
				t.Errorf("exact lazy unknowns %+v / %v", p, err)
			}
		})
	}
	group.Wait()
	if err := room.WithSnapshot(handle.QueryID, func(s *Snapshot) error {
		delta := s.drill[0].cost.unknown.HeapBytes()
		if delta == 0 || room.RetainedBytes() != baseline+delta {
			t.Fatalf("lazy charge should be made once: base %d, delta %d, retained %d", baseline, delta, room.RetainedBytes())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	room.Release(handle.QueryID)
	if room.RetainedBytes() != 0 {
		t.Fatal("lazy cache charge remained after snapshot release")
	}
}

func TestQueryInstantRangeWirePreservesNonexistentCivilMinuteAndCanonicalZone(t *testing.T) {
	start, end, zone := "2026-03-08T02:30", "2026-03-08T04:00", "america/NEW_YORK"
	loc, label, err := timeutil.ResolveTZ(&zone)
	if err != nil {
		t.Fatal(err)
	}
	asOf := time.Date(2026, 3, 8, 10, 0, 0, 0, time.UTC)
	r, err := timeutil.ResolveQueryRange(timeutil.QueryRangeOptions{StartAt: &start, EndAt: &end}, asOf, loc)
	if err != nil {
		t.Fatal(err)
	}
	s := &Snapshot{prepared: Prepared{AsOf: asOf, Timezone: loc, TZLabel: label, Range: r}}
	b, err := json.Marshal(s.handle())
	if err != nil || !strings.Contains(string(b), `"timezone":"america/NEW_YORK","asOf":"2026-03-08T06:00:00-04:00[America/New_York]","range":{"granularity":"instant","start_local":"2026-03-08T02:30","end_local":"2026-03-08T04:00","start":"2026-03-08T07:30:00Z","end":"2026-03-08T08:00:00Z"}`) {
		t.Fatalf("frozen civil wire %s / %v", b, err)
	}
	s.prepared.Timezone, s.prepared.TZLabel = time.UTC, "Etc/Unknown"
	if got := s.AsOfText(); got != "2026-03-08T10:00:00Z[Etc/Unknown]" {
		t.Fatalf("unknown zone displayed as %q", got)
	}
}

func queryTestDB(t *testing.T) *history.DB {
	t.Helper()
	db, err := history.Open(context.Background(), filepath.Join(testutil.RecycledTempDir(t), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func queryTestWrite(t *testing.T, db *history.DB, key, record string, at time.Time) {
	t.Helper()
	_, err := db.WriteCollected(context.Background(), []history.EventWrite{{
		EventKey: key, TS: at, ObservedAt: at, RecordID: &record,
		App: model.ClaudeCode, ModelRaw: "synthetic-model", ModelIdentity: "syntheticmodel",
		Tokens: model.TokenCounts{Input: 1_000_000}, Precedence: history.NativeLog,
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func queryTestPrepare(db *history.DB, revision string, rate uint64, collectionBytes int) func(context.Context) (Prepared, error) {
	return func(ctx context.Context) (Prepared, error) {
		loc := time.UTC
		asOf := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
		window, err := timeutil.ResolveQueryRange(timeutil.QueryRangeOptions{}, asOf, loc)
		if err != nil {
			return Prepared{}, err
		}
		r, err := db.ReadSnapshot(context.WithoutCancel(ctx))
		if err != nil {
			return Prepared{}, err
		}
		p := pricing.New()
		p.AddEntry(pricing.Entry{Display: "synthetic-model", Plan: pricing.PricePlan{Base: pricing.PriceRates{Input: pricing.FixedRate(decimal.FromUint64(rate))}}})
		return Prepared{
			Read: r, Pricing: p, PricingRevision: revision, MainFingerprint: "fixed-tests",
			Timezone: loc, TZLabel: "UTC", Range: window, AsOf: asOf, CollectionRetainedBytes: collectionBytes,
		}, nil
	}
}
