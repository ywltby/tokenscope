package integration_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func portQueryBudgetPrepare(t *testing.T, db *history.DB, p *pricing.Pricing, rng timeutil.QueryRangeOptions, extra int) func(context.Context) (query.Prepared, error) {
	t.Helper()
	r, err := timeutil.ResolveQueryRange(rng, portFrozenClock, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context) (query.Prepared, error) {
		read, err := db.ReadSnapshot(context.WithoutCancel(ctx))
		return query.Prepared{Read: read, Pricing: p, PricingRevision: "synthetic", Timezone: time.UTC, TZLabel: "UTC", AsOf: portFrozenClock, Range: r,
			MainFingerprint: "quota", CollectionRetainedBytes: extra}, err
	}
}

func portQuotaDB(t *testing.T, n int, long bool) (string, *history.DB) {
	t.Helper()
	p, db := portOpenStorage(t)
	var events []history.EventWrite
	for i := range n {
		e := portHistoryFact(fmt.Sprintf("row-%d", i), portTokens(100, 10, 0, 0))
		record, project := fmt.Sprintf("row-%d", i), "C:/synthetic/project"
		if long {
			e.ModelRaw = "provider/" + strings.Repeat("m", 400)
			e.ModelIdentity = e.ModelRaw
			project = "C:/" + strings.Repeat("p", 400)
		}
		e.RecordID, e.ProjectKey = &record, &project
		events = append(events, e)
	}
	if got := portWriteHistory(t, db, events...); got.Inserted != uint64(n) {
		t.Fatalf("seed=%+v", got)
	}
	return p, db
}

func TestPortQueryBudgetSeparatesRetainedRowsPricesAndPayload(t *testing.T) {
	const count = 40
	ctx := context.Background()
	path, warehouse := portQuotaDB(t, count, false)
	_, long := portQuotaDB(t, count, true)
	quota := query.NewManager(query.Config{})
	defer quota.Close()
	price := pricing.New()
	emptyDate := "2020-01-01"
	begin := func(db *history.DB, p *pricing.Pricing, opts timeutil.QueryRangeOptions) (int, query.QueryHandle) {
		t.Helper()
		start := quota.RetainedBytes()
		h, err := quota.Begin(ctx, portQueryBudgetPrepare(t, db, p, opts, 0))
		if err != nil {
			t.Fatal(err)
		}
		return quota.RetainedBytes() - start, h
	}
	empty, eh := begin(warehouse, price, timeutil.QueryRangeOptions{To: &emptyDate})
	zero, err := quota.Events(ctx, eh.QueryID, query.EventFilter{})
	if err != nil || zero.Total != 0 || empty <= 0 || empty >= count*256 {
		t.Fatalf("empty range retained=%d page=%+v err=%v", empty, zero, err)
	}
	rows, h := begin(warehouse, price, timeutil.QueryRangeOptions{})
	if rows-empty < count*int(unsafe.Sizeof(history.QueryRow{})) {
		t.Fatalf("row index did not increase charge: empty=%d full=%d", empty, rows)
	}
	withLong, lh := begin(long, price, timeutil.QueryRangeOptions{})
	if withLong > rows+16*1024 {
		t.Fatalf("long nonretained event strings changed charge: short=%d long=%d", rows, withLong)
	}
	var source strings.Builder
	for i := range 30 {
		fmt.Fprintf(&source, "[[model]]\nprefix = \"bench-%02d\"\ninput = 1.01234567890123456789\noutput = 2\n"+
			"[[model.segment]]\nmin_tokens = 200000\ninput = 3\noutput = 4\n"+
			"[[model.schedule]]\nlabel = \"night-%02d\"\ntimezone = \"UTC\"\ninput = 0.5\noutput = 0.5\n"+
			"[[model.schedule.period]]\nstart_time = \"00:00\"\nend_time = \"08:00\"\ninput = 0.2\noutput = 0.2\n", i, i)
	}
	dir := filepath.Dir(path)
	pricePath := filepath.Join(dir, "pricing.toml")
	portWrite(t, pricePath, source.String())
	var loader pricing.Loader
	loaded := loader.LoadCached(pricing.SourcePaths{External: pricePath, ModelsDev: filepath.Join(dir, "none-md.json"), OpenRouter: filepath.Join(dir, "none-or.json")},
		filepath.Join(dir, "pricing-index.json"))
	if n := len(loaded.Pricing.Entries()); n != 30 {
		t.Fatalf("nested price fixtures loaded %d candidates", n)
	}
	withNested, nh := begin(warehouse, loaded.Pricing, timeutil.QueryRangeOptions{})
	if withNested <= rows {
		t.Fatalf("nested rates uncharged: priced=%d no quotes=%d", withNested, rows)
	}
	for _, id := range []string{eh.QueryID, h.QueryID, lh.QueryID, nh.QueryID} {
		quota.Release(id)
	}
	if quota.RetainedBytes() != 0 {
		t.Fatalf("release leaked %d bytes", quota.RetainedBytes())
	}
}

func TestPortQueryBudgetConcurrentBorrowAndExplicitUsableFailure(t *testing.T) {
	ctx := context.Background()
	_, db := portQuotaDB(t, 30, false)
	opts := timeutil.QueryRangeOptions{}
	prices := pricing.New()
	prepared := portQueryBudgetPrepare(t, db, prices, opts, 0)
	measure := query.NewManager(query.Config{})
	x, err := measure.Begin(ctx, prepared)
	if err != nil {
		t.Fatal(err)
	}
	one := measure.RetainedBytes()
	measure.Release(x.QueryID)
	if err := measure.Close(); err != nil {
		t.Fatal(err)
	}
	limit := one + one/2
	m := query.NewManager(query.Config{BudgetBytes: limit})
	defer m.Close()
	old, err := m.Begin(ctx, prepared)
	if err != nil {
		t.Fatal(err)
	}
	displayed, err := m.Begin(ctx, prepared)
	if err != nil {
		t.Fatal(err)
	}
	if m.RetainedBytes() > limit {
		t.Fatalf("sequential admission over limit: %d > %d", m.RetainedBytes(), limit)
	}
	if _, err := m.Events(ctx, old.QueryID, query.EventFilter{}); !errors.Is(err, query.ErrQueryExpired) {
		t.Fatalf("LRU must evict reclaimable old handle: %v", err)
	}

	entered, unblock := make(chan struct{}), make(chan struct{})
	borrowDone := make(chan error, 1)
	go func() {
		borrowDone <- m.WithSnapshot(displayed.QueryID, func(*query.Snapshot) error {
			close(entered)
			<-unblock
			return nil
		})
	}()
	select {
	case <-entered:
	case err := <-borrowDone:
		t.Fatalf("displayed borrow failed: %v", err)
	}
	defer func() {
		close(unblock)
		if err := <-borrowDone; err != nil {
			t.Error(err)
		}
		m.Release(displayed.QueryID)
		if m.RetainedBytes() != 0 {
			t.Errorf("quota after final release: %d", m.RetainedBytes())
		}
	}()
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			_, err := m.Begin(ctx, prepared)
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, query.ErrQueryBudget) || !strings.Contains(err.Error(), "缩小时间范围") ||
			!strings.Contains(err.Error(), "已保留 ") || !strings.Contains(err.Error(), "闲置会话超过 600 秒自动回收") {
			t.Fatalf("concurrent held-reader rejection not actionable: %v", err)
		}
	}
	over := portQueryBudgetPrepare(t, db, prices, opts, limit*2)
	if _, err := m.Begin(ctx, over); !errors.Is(err, query.ErrQueryBudget) ||
		!strings.Contains(err.Error(), fmt.Sprintf("（约合 %.2f MiB）超出单会话预算", float64(one+limit*2)/(1024*1024))) ||
		!strings.Contains(err.Error(), "缩小时间范围") || !strings.Contains(err.Error(), "不按要求截断数据") {
		t.Fatalf("single-session size failure missing retained-budget units: %v", err)
	}
	if m.RetainedBytes() != one || m.RetainedBytes() > limit {
		t.Fatalf("failed admission charged %d, expected %d", m.RetainedBytes(), one)
	}
	visible, err := m.Events(ctx, displayed.QueryID, query.EventFilter{})
	if err != nil || visible.Total != 30 || len(visible.Rows) != 30 {
		t.Fatalf("failed admission truncated the displayed query: %+v %v", visible, err)
	}
}

func TestPortQueryBuildSamplesHeapSeparatelyFromSessionCharge(t *testing.T) {
	const n = 1500
	ctx := context.Background()
	_, db := portQuotaDB(t, n, false)
	m := query.NewManager(query.Config{})
	defer m.Close()
	opts := portQueryBudgetPrepare(t, db, pricing.New(), timeutil.QueryRangeOptions{}, 0)
	var id query.QueryHandle
	var err error
	start := time.Now()
	peak := portHeapSample(func() { id, err = m.Begin(ctx, opts) })
	if err != nil {
		t.Fatal(err)
	}
	charged := m.RetainedBytes()
	if peak == 0 || charged <= 0 || charged >= n*256 {
		t.Fatalf("independent heap vs retained measurements missing: heap=%d charged=%d", peak, charged)
	}
	t.Logf("query build rows=%d time=%s sampled HeapAlloc=%d retained budget=%d", n, time.Since(start), peak, charged)
	if !m.Release(id.QueryID) || m.RetainedBytes() != 0 {
		t.Fatal("released rows still charged")
	}
}
