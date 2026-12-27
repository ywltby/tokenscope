package integration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

var portVariantApps = [...]model.AgentKind{model.ClaudeCode, model.Codex, model.WorkBuddy, model.WorkBuddyAI}
var portVariantStart = time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

const portVariantDays = 30
const portVariantModels = 20
const portVariantPrices = 9000

func portSeedVariants(t *testing.T, path string, n int) {
	t.Helper()
	ctx := context.Background()
	h, err := history.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for start := 0; start < n; start += 1000 {
		var writes []history.EventWrite
		for i := start; i < min(n, start+1000); i++ {
			e := portHistoryFact(fmt.Sprintf("variant:%d", i), portTokens(1000+uint64(i%97), 100+uint64(i%31), uint64(i%13), 500+uint64(i%53)))
			e.App = portVariantApps[i%len(portVariantApps)]
			e.TS = portVariantStart.AddDate(0, 0, i%portVariantDays).Add(time.Duration(i/portVariantDays) * time.Second)
			e.ObservedAt = e.TS
			e.ModelRaw = fmt.Sprintf("synthetic-model-%d", i%portVariantModels)
			e.ModelIdentity = fmt.Sprintf("syntheticmodel%d", i%portVariantModels)
			rid, project := fmt.Sprintf("row:%06d", i), fmt.Sprintf("C:/synthetic/project/%02d", i%10)
			e.RecordID, e.ProjectKey = &rid, &project
			writes = append(writes, e)
		}
		if out, err := h.WriteCollected(ctx, writes, nil); err != nil || out.Inserted != uint64(len(writes)) {
			t.Fatalf("variant seed=%+v %v", out, err)
		}
	}
}

func portSeedVariantRollups(t *testing.T, path string, days, models int) {
	t.Helper()
	ctx := context.Background()
	h, err := history.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var rollups []history.DailyRollupWrite
	for d := range days {
		for m := range models {
			rollups = append(rollups, history.DailyRollupWrite{LogicalSource: "variant", Day: portVariantStart.AddDate(0, 0, d).Format(time.DateOnly),
				SourceTZ: "UTC", App: model.ClaudeCode, ProviderID: "synthetic", Model: fmt.Sprintf("synthetic-model-%d", m),
				RequestCount: 12, Tokens: portTokens(12_000, 1200, 120, 6000), InputSemantics: 2})
		}
	}
	apply, err := h.ApplyRollupImport(ctx, rollups, history.KeepExisting, history.ImportRunRecord{LogicalSource: "variant", SourcePath: "synthetic", SourceSchema: "test",
		StartedUTC: "2026-08-01T00:00:00Z", Status: "committed", ImportRevision: 1}, nil)
	if err != nil || apply.Rollups.Inserted != uint64(len(rollups)) {
		t.Fatalf("seed rollups: %+v %v", apply, err)
	}
}

func TestPortFilteredQueryVariantSequence(t *testing.T) {
	parallelPortFixture(t)
	root := testutil.RecycledTempDir(t)
	data := filepath.Join(root, "owned")
	path := filepath.Join(data, "history.db")
	n, runs := 2_000, 3
	withRollups := os.Getenv(portScaleEnv) == "1"
	if withRollups {
		n, runs = 50_000, 6
	}
	portSeedVariants(t, path, n)
	if withRollups {
		portSeedVariantRollups(t, path, portVariantDays, 2)
	}
	var pricingText strings.Builder
	for i := range portVariantPrices {
		fmt.Fprintf(&pricingText, "[[model]]\nprefix = \"synthetic-model-%d\"\ninput = 1.%02d\noutput = 4.%02d\ncache_write = 1.25\ncache_read = 0.25\n", i, i%100, i%100)
	}
	portWrite(t, filepath.Join(data, "pricing.toml"), pricingText.String())
	ctx := context.Background()
	s := portService(t)
	base := portReportOptions(data, []report.SourcePlan{})
	base.AsOf = time.Date(2026, 7, 23, 11, 0, 0, 0, time.UTC)
	if _, changed, err := s.CollectOnly(ctx, base); err != nil || changed {
		t.Fatalf("empty clamp startup changed warehouse: %v %v", changed, err)
	}
	c := model.ClaudeCode
	days, hours := uint32(7), uint32(24)
	type variant struct {
		name string
		app  *model.AgentKind
		by   aggregate.GroupBy
		rng  timeutil.QueryRangeOptions
	}
	variants := []variant{
		{"all-day", nil, aggregate.ByDay, timeutil.QueryRangeOptions{}},
		{"claude-model", &c, aggregate.ByModel, timeutil.QueryRangeOptions{}},
		{"all-day-7", nil, aggregate.ByDay, timeutil.QueryRangeOptions{Days: &days}},
		{"all-project", nil, aggregate.ByProject, timeutil.QueryRangeOptions{}},
		{"all-agent", nil, aggregate.ByAgent, timeutil.QueryRangeOptions{}},
		{"claude-day", &c, aggregate.ByDay, timeutil.QueryRangeOptions{}},
		{"claude-day-7", &c, aggregate.ByDay, timeutil.QueryRangeOptions{Days: &days}},
		{"all-day-24h", nil, aggregate.ByDay, timeutil.QueryRangeOptions{RollingHours: &hours}},
		{"all-model", nil, aggregate.ByModel, timeutil.QueryRangeOptions{}},
		{"all-day-repeat", nil, aggregate.ByDay, timeutil.QueryRangeOptions{}},
	}
	var timeline [10][3][]time.Duration
	stable := make([]string, len(variants))
	for round := range runs {
		for i, v := range variants {
			opts := base
			opts.Agent, opts.By, opts.Range = v.app, v.by, v.rng
			start := time.Now()
			h, err := s.QueryBegin(ctx, opts, false)
			if err != nil {
				t.Fatal(err)
			}
			begin := time.Since(start)
			start = time.Now()
			sum, err := s.QuerySummary(ctx, h.QueryID)
			if err != nil {
				t.Fatal(err)
			}
			summaryTime := time.Since(start)
			start = time.Now()
			page, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{})
			pageTime := time.Since(start)
			if err != nil {
				t.Fatal(err)
			}
			if !s.Release(h.QueryID) {
				t.Fatal("release failed")
			}
			if sum.Totals.Requests == 0 || page.Total == 0 || len(page.Rows) != min(int(page.Total), 200) {
				t.Fatalf("unpopulated variant %s: %+v %v", v.name, sum.Totals, page.Total)
			}
			if !withRollups {
				var count uint64
				b := model.TokenCounts{}
				for j := range n {
					day := j%portVariantDays + 1
					if v.app != nil && *v.app != portVariantApps[j%4] || v.rng.Days != nil && (day < 17 || day > 23) || v.rng.RollingHours != nil && day != 23 {
						continue
					}
					count++
					b.Input += 1000 + uint64(j%97)
					b.Output += 100 + uint64(j%31)
					b.CacheWrite += uint64(j % 13)
					b.CacheRead += 500 + uint64(j%53)
				}
				if count != sum.Totals.Requests || count != page.Total {
					t.Fatalf("variant %s requests=%d page total=%d want=%d", v.name, sum.Totals.Requests, page.Total, count)
				}
				portAssertBuckets(t, sum.Totals.Tokens, b)
			}
			var id []string
			for _, r := range page.Rows {
				id = append(id, r.RowID)
			}
			fingerprint := fmt.Sprintf("%d|%s|%s|%s|%d|%d|%v", sum.Totals.Requests, sum.Totals.Tokens.Total().String(), sum.Totals.CostUSD.String(), sum.By, len(sum.Groups), page.Total, id)
			if round == 0 {
				stable[i] = fingerprint
			} else if stable[i] != fingerprint {
				t.Fatalf("%s changed between repeated rounds", v.name)
			}
			if round > 0 {
				timeline[i][0] = append(timeline[i][0], begin)
				timeline[i][1] = append(timeline[i][1], summaryTime)
				timeline[i][2] = append(timeline[i][2], pageTime)
			}
		}
	}
	if stable[0] != stable[9] {
		t.Fatal("same filter at end of the sequence changed its result")
	}
	for i, v := range variants {
		for j := range 3 {
			slices.Sort(timeline[i][j])
		}
		record := func(d []time.Duration) string { return fmt.Sprintf("%s/%s", d[len(d)/2], d[len(d)-1]) }
		t.Logf("rows=%d variant=%s p50/p95 begin=%s summary=%s page=%s", n, v.name, record(timeline[i][0]), record(timeline[i][1]), record(timeline[i][2]))
	}
}

// Bind coverage narrowing to the production QueryBegin, without a production
// counter. The deliberately invalid payloads are still indexable, but trying
// to decode either unrelated row as coverage detail must fail the query.
func TestPortCoverageScanReadsOnlyChosenAppsAndStoredModelAliases(t *testing.T) {
	parallelPortFixture(t)
	root := testutil.RecycledTempDir(t)
	data := filepath.Join(root, "owned")
	p := filepath.Join(data, "history.db")
	portSeedVariants(t, p, 4_000)
	portSeedVariantRollups(t, p, 1, 1)
	synthetic := func(allowed bool) {
		t.Helper()
		db, err := sqliteengine.OpenReadWrite(p, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if allowed {
			if _, err = db.Exec("UPDATE usage_events SET input_tokens='invalid' WHERE id=1"); err != nil {
				t.Fatal(err)
			}
		} else {
			// id 2 matches the selected model but not the application.
			// id 5 matches the application but not the selected model.
			// id 1 is indexed under an equivalent stored spelling and
			// must be consulted when the positive control corrupts it.
			if _, err = db.Exec(`
				UPDATE usage_events SET input_tokens='invalid',model_raw='synthetic-model-0',model_identity='syntheticmodel0' WHERE id=2;
				UPDATE usage_events SET input_tokens='invalid' WHERE id=5;
				UPDATE usage_events SET model_identity='synthetic-model-0' WHERE id=1;
			`); err != nil {
				t.Fatal(err)
			}
		}
	}
	synthetic(false)
	ctx := context.Background()
	opts := portReportOptions(data, []report.SourcePlan{})
	s := portService(t)
	h, err := s.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatalf("outside-coverage payload was read: %v", err)
	}
	if !s.Release(h.QueryID) {
		t.Fatal("release failed")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	synthetic(true)
	if _, err := portService(t).QueryBegin(ctx, opts, true); err == nil {
		t.Fatal("positive control: corrupt chosen coverage payload was not decoded")
	}
}
