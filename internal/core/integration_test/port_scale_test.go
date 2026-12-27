package integration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const portScaleEnv = "TOKENSCOPE_SYNTHETIC_SCALE"

var portFrozenClock = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

// Only parallelize fixtures with private databases, sources and services.
// Keep each upgrade or reimport sequence in order, and keep opt-in scale
// measurements and process-wide heap samples serial.
func parallelPortFixture(t *testing.T) {
	t.Helper()
	if os.Getenv(portScaleEnv) != "1" {
		t.Parallel()
	}
}

// Baseline perf_synthetic_rounds.rs: 40 source files, 12,000 requests,
// one true cold collection followed by three fresh warm rounds.
func TestPortSyntheticColdWarmRounds(t *testing.T) {
	parallelPortFixture(t)
	portCollectionScale(t, 4, 10, 300, 0, 0, 3)
}

// Baseline perf_history_real.rs (AC09): 42,000 Claude requests plus 10,000
// Codex. All inputs are generated below; the real-source oracle is never run.
func TestPortAC09SyntheticCollection(t *testing.T) {
	if os.Getenv(portScaleEnv) != "1" {
		t.Skip("set " + portScaleEnv + "=1 to run the isolated 52,000-request gate")
	}
	portCollectionScale(t, 6, 20, 350, 20, 500, 3)
}

type portNativeExpected struct {
	requests uint64
	tokens   model.TokenCounts
	records  []portNativeRecord
	projects []string
}

type portNativeRecord struct {
	at      time.Time
	input   uint64
	output  uint64
	write   uint64
	read    uint64
	project string
}

func portCollectionScale(t *testing.T, slugs, claudeFiles, claudeRows, codexFiles, codexRows, warm int) {
	t.Helper()
	root := testutil.RecycledTempDir(t)
	data, claudeRoot, codexRoot := filepath.Join(root, "owned"), filepath.Join(root, "claude"), filepath.Join(root, "codex")
	paths := []report.SourcePlan{{Agent: model.ClaudeCode, Root: claudeRoot}}
	if codexFiles > 0 {
		paths = append(paths, report.SourcePlan{Agent: model.Codex, Root: codexRoot})
	}
	var expected portNativeExpected
	for slug := range slugs {
		project := filepath.ToSlash(filepath.Join(root, "projects", fmt.Sprintf("claude-%d", slug)))
		expected.projects = append(expected.projects, project)
		for file := range claudeFiles {
			var buf strings.Builder
			for i := range claudeRows {
				n := (slug*claudeFiles+file)*claudeRows + i
				at := time.Date(2026, 7, 11, 0, 0, 0, 0, time.UTC).Add(time.Duration(n) * 10 * time.Second)
				in, out, cw, cr := 100+uint64(i%31), 9+uint64(i%11), uint64(i%5), uint64(i%17)
				expected.add(at, in, out, cw, cr, project)
				fmt.Fprintf(&buf, "{\"type\":\"assistant\",\"timestamp\":%q,\"sessionId\":\"c-%d-%d\",\"cwd\":%q,\"message\":{\"id\":\"c-%d-%d-%d\",\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":%d,\"output_tokens\":%d,\"cache_creation_input_tokens\":%d,\"cache_read_input_tokens\":%d}}}\n",
					at.Format(time.RFC3339), slug, file, project, slug, file, i, in, out, cw, cr)
			}
			portWrite(t, filepath.Join(claudeRoot, fmt.Sprintf("project-%d", slug), fmt.Sprintf("session-%d.jsonl", file)), buf.String())
		}
	}
	for file := range codexFiles {
		var buf strings.Builder
		project := filepath.ToSlash(filepath.Join(root, "projects", fmt.Sprintf("codex-%d", file)))
		expected.projects = append(expected.projects, project)
		first := time.Date(2026, 7, 21, 6, 0, 4, 0, time.UTC).Add(time.Duration(file*codexRows) * 5 * time.Second)
		fmt.Fprintf(&buf, "{\"timestamp\":%q,\"type\":\"session_meta\",\"payload\":{\"id\":\"x-%d\",\"cwd\":%q}}\n", first.Format(time.RFC3339), file, project)
		fmt.Fprintf(&buf, "{\"timestamp\":%q,\"type\":\"turn_context\",\"payload\":{\"model\":\"gpt-5.6\",\"cwd\":%q}}\n", first.Format(time.RFC3339), project)
		for i := range codexRows {
			at := first.Add(time.Duration(i) * 5 * time.Second)
			raw, out, cached := 300+uint64(i), 12+uint64(i%7), uint64(i%19)
			expected.add(at, raw-cached, out, 0, cached, project)
			fmt.Fprintf(&buf, "{\"timestamp\":%q,\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"last_token_usage\":{\"input_tokens\":%d,\"output_tokens\":%d,\"cached_input_tokens\":%d,\"total_tokens\":%d}}}}\n", at.Format(time.RFC3339), raw, out, cached, raw+out)
		}
		portWrite(t, filepath.Join(codexRoot, "2026", "07", "21", fmt.Sprintf("rollout-%d.jsonl", file)), buf.String())
	}
	sort.Strings(expected.projects)
	prices := "[[model]]\nprefix = \"claude-sonnet-4-5\"\ninput = 1\noutput = 2\ncache_write = 4\ncache_read = 8\n"
	prices += "[[model]]\nprefix = \"gpt-5.6\"\ninput = 1\noutput = 2\ncache_write = 4\ncache_read = 8\n"
	portWrite(t, filepath.Join(data, "pricing.toml"), prices)
	zone := "UTC"
	ctx := context.Background()
	// Inject every source plan and the absolute product data root. No process
	// environment, home discovery, real source, or external pricing is used.
	opts := report.SummaryOptions{DataDir: data, SourcePlans: paths, Timezone: &zone,
		AsOf: portFrozenClock, By: aggregate.ByProject, Rollups: report.DetailOnly, Trigger: report.Manual}
	service := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New()})
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	wantCost := portExpectedCost(t, expected.tokens)
	wantFiles := uint64(slugs*claudeFiles + codexFiles)
	var coldCollect, coldRead time.Duration
	var warmCollect, warmRead []time.Duration
	for round := 0; round <= warm; round++ {
		start := time.Now()
		_, changed, err := service.CollectOnly(ctx, opts)
		collect := time.Since(start)
		if err != nil || changed != (round == 0) {
			t.Fatalf("round=%d collection changed=%v err=%v", round, changed, err)
		}
		start = time.Now()
		h, err := service.QueryBegin(ctx, opts, false)
		if err != nil {
			t.Fatal(err)
		}
		begin := time.Since(start)
		start = time.Now()
		s, err := service.QuerySummary(ctx, h.QueryID)
		read := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("round=%d query_begin=%s query_summary=%s", round, begin, read)
		if round == 0 {
			coldCollect, coldRead = collect, read
		} else {
			warmCollect, warmRead = append(warmCollect, collect), append(warmRead, read)
		}
		if s.Totals.Requests != expected.requests ||
			s.Totals.CostUSD.String() != wantCost.String() || len(s.Warnings) != 0 {
			t.Fatalf("round=%d totals=%+v want requests=%d costs=%s warnings=%v", round, s.Totals, expected.requests, wantCost, s.Warnings)
		}
		portAssertBuckets(t, s.Totals.Tokens, expected.tokens)
		projects := make([]string, 0, len(s.Groups))
		for _, g := range s.Groups {
			if g.Key != s.Totals.Key {
				projects = append(projects, g.Key)
			}
		}
		sort.Strings(projects)
		if !reflect.DeepEqual(projects, expected.projects) {
			t.Fatalf("projects=%v want=%v", projects, expected.projects)
		}
		var scanned uint64
		for _, s := range s.Sources {
			scanned += s.Stats.FilesScanned
		}
		if scanned != wantFiles {
			t.Fatalf("files=%d want=%d", scanned, wantFiles)
		}
		if round == 0 || round == warm {
			portCompareSourcePages(t, service, h.QueryID, expected)
		}
		if !service.Release(h.QueryID) {
			t.Fatal("query session leaked")
		}
	}
	t.Logf("AC09 synthetic files=%d requests=%d bytes-model=exact cold_collect=%s cold_query=%s warm_collect=%v warm_query=%v",
		wantFiles, expected.requests, coldCollect, coldRead, warmCollect, warmRead)
}

func (e *portNativeExpected) add(at time.Time, in, out, write, read uint64, project string) {
	e.requests++
	e.tokens.Input += in
	e.tokens.Output += out
	e.tokens.CacheWrite += write
	e.tokens.CacheRead += read
	e.records = append(e.records, portNativeRecord{at, in, out, write, read, project})
}

func portWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func portCompareSourcePages(t *testing.T, service *report.Service, id string, e portNativeExpected) {
	t.Helper()
	ctx, limit := context.Background(), 200
	var before *string
	for page := range 3 {
		got, err := service.QueryEvents(ctx, id, query.EventFilter{Limit: &limit, Before: before})
		if err != nil || got.Total != e.requests || len(got.Rows) != limit {
			t.Fatalf("source page %d rows=%d total=%d err=%v", page, len(got.Rows), got.Total, err)
		}
		for k, row := range got.Rows {
			want := e.records[len(e.records)-1-(page*limit+k)]
			if row.TS != want.at.Format("2006-01-02 15:04:05") || row.Project != want.project ||
				row.Input.String() != fmt.Sprint(want.input) || row.Output.String() != fmt.Sprint(want.output) ||
				row.CacheWrite.String() != fmt.Sprint(want.write) || row.CacheRead.String() != fmt.Sprint(want.read) {
				t.Fatalf("source page %d row=%d got=%+v want=%+v", page, k, row, want)
			}
		}
		before = &got.Rows[len(got.Rows)-1].Cursor
	}
}

func portExpectedCost(t *testing.T, b model.TokenCounts) decimal.Decimal {
	t.Helper()
	cost, err := decimal.ParseInput(fmt.Sprintf("%d.%06d", (b.Input+2*b.Output+4*b.CacheWrite+8*b.CacheRead)/1_000_000,
		(b.Input+2*b.Output+4*b.CacheWrite+8*b.CacheRead)%1_000_000))
	if err != nil {
		t.Fatal(err)
	}
	return cost
}

func portAssertBuckets(t *testing.T, got model.BigTokenCounts, want model.TokenCounts) {
	t.Helper()
	if got.Input.String() != fmt.Sprint(want.Input) || got.Output.String() != fmt.Sprint(want.Output) ||
		got.CacheWrite.String() != fmt.Sprint(want.CacheWrite) || got.CacheRead.String() != fmt.Sprint(want.CacheRead) {
		t.Fatalf("buckets: got %+v want %+v", got, want)
	}
}

// Baseline history_queries.rs uses 40,000 in its routine streamed test and
// one million in N05. The same prepared query and assertions cover both.
func TestPortHistoryQueryScale(t *testing.T) {
	n := 40_000
	if os.Getenv(portScaleEnv) == "1" {
		n = 1_000_000
	}
	ctx := context.Background()
	path := filepath.Join(testutil.RecycledTempDir(t), "history.db")
	h, err := history.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	portSeedHistory(t, path, n)
	seedTime := time.Since(start)
	h, err = history.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	})
	manager := query.NewManager(query.Config{})
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	rng, err := timeutil.ResolveQueryRange(timeutil.QueryRangeOptions{}, portFrozenClock, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	var handle query.QueryHandle
	price := pricing.New()
	prep := func(c context.Context) (query.Prepared, error) {
		r, err := h.ReadSnapshot(context.WithoutCancel(c))
		return query.Prepared{Read: r, AsOf: portFrozenClock, Timezone: time.UTC, TZLabel: "UTC", Range: rng,
			Pricing: price, PricingRevision: "synthetic", MainFingerprint: "history-scale"}, err
	}
	start = time.Now()
	var beginErr error
	buildPeak := portHeapSample(func() { handle, beginErr = manager.Begin(ctx, prep) })
	build := time.Since(start)
	if beginErr != nil {
		t.Fatal(beginErr)
	}
	charged := manager.RetainedBytes()
	if charged <= 0 || charged >= n*256 || charged >= query.MaxRetainedQueryBytes {
		t.Fatalf("rows=%d retained=%d above N05 limit", n, charged)
	}
	var summary aggregate.Aggregated
	var summaryErr error
	start = time.Now()
	summaryPeak := portHeapSample(func() {
		s := aggregate.NewState(aggregate.ByModel, time.UTC, price)
		summaryErr = manager.WithSnapshot(handle.QueryID, func(snap *query.Snapshot) error {
			return snap.ForEachSummary(ctx, s.PushEvent)
		})
		if summaryErr == nil {
			summary, summaryErr = s.Finish()
		}
	})
	elapsed := time.Since(start)
	if summaryErr != nil || summary.Totals.Requests != uint64(n) {
		t.Fatalf("history summary=%+v err=%v", summary, summaryErr)
	}
	portAssertBuckets(t, summary.Totals.Tokens, model.TokenCounts{Input: 100 * uint64(n), Output: 10 * uint64(n)})
	limit := 1001
	var before *string
	for p := range 2 {
		page, err := manager.Events(ctx, handle.QueryID, query.EventFilter{Limit: &limit, Before: before})
		if err != nil || page.Total != uint64(n) || len(page.Rows) != 1000 {
			t.Fatalf("cap page=%d rows=%d total=%d err=%v", p, len(page.Rows), page.Total, err)
		}
		for i, row := range page.Rows {
			if want := fmt.Sprintf("event:%d", n-p*1000-i); row.RowID != want {
				t.Fatalf("page=%d row=%d id=%s want=%s", p, i, row.RowID, want)
			}
		}
		before = &page.Rows[len(page.Rows)-1].Cursor
	}
	if !manager.Release(handle.QueryID) || manager.RetainedBytes() != 0 {
		t.Fatalf("release leaked %d bytes", manager.RetainedBytes())
	}
	t.Logf("N05 synthetic rows=%d seed=%s build=%s summary=%s retained=%d bytes (%.2f/row), sampled HeapAlloc build=%d summary=%d",
		n, seedTime, build, elapsed, charged, float64(charged)/float64(n), buildPeak, summaryPeak)
}

func portSeedHistory(t *testing.T, path string, n int) {
	t.Helper()
	db, err := sqliteengine.OpenReadWrite(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// This fixture deliberately bypasses ingestion and uses the real schema.
	// AC09 tests the parser/writer pipeline at the separate 52k scale.
	const sql = `WITH RECURSIVE seq(id) AS (
	  SELECT ?1 UNION ALL SELECT id+1 FROM seq WHERE id < ?2
	)
	INSERT INTO usage_events(id,event_key,app,ts_seconds,ts_nanos,model_raw,
	  model_identity,identity_revision,record_id,input_tokens,output_tokens,
	  cache_write_tokens,cache_read_tokens,origin_rank,observed_at_utc,
	  observed_at_seconds,observed_at_nanos,parser_revision)
	SELECT id,'synthetic:' || id,'claude-code',1783728000+id,0,'synthetic-model',
	  'syntheticmodel',1,'row-' || id,'100','10','0','0',1,'2026-07-11T00:00:00Z',
	  1783728000,0,3 FROM seq;`
	for start := 1; start <= n; start += 10_000 {
		if _, err := db.Exec(sql, start, min(start+9999, n)); err != nil {
			t.Fatal(err)
		}
	}
}

// HeapAlloc windows are sampled, not represented as process RSS or continuous
// peaks. N05 checks retained-budget limits separately from heap observations.
func portHeapSample(fn func()) uint64 {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	first := stats.HeapAlloc
	done, result := make(chan struct{}), make(chan uint64, 1)
	go func() {
		high := first
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				runtime.ReadMemStats(&stats)
				high = max(high, stats.HeapAlloc)
			case <-done:
				runtime.ReadMemStats(&stats)
				result <- max(high, stats.HeapAlloc)
				return
			}
		}
	}()
	fn()
	close(done)
	return <-result
}
