package e2e

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPricingFixtureUsesExactBoundaryAndScheduleRates(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data := filepath.Join(root, "tokenscope")
	if err := writePricingFixture(root); err != nil {
		t.Fatal(err)
	}
	if err := writeBusinessFixtureFile(filepath.Join(data, "pricing.toml"), []byte(businessPricingRules)); err != nil {
		t.Fatal(err)
	}
	stamp := "2026-12-05T12:00:00+08:00[Asia/Shanghai]"
	if _, err := modelsdev.SyncWithBody(filepath.Join(data, "pricing-modelsdev.json"), []byte(businessModelsBody), stamp); err != nil {
		t.Fatal(err)
	}
	if _, err := openrouter.SyncWithBody(filepath.Join(data, "pricing-openrouter.json"), []byte(businessRouterBody), stamp); err != nil {
		t.Fatal(err)
	}
	dc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	service := report.NewService(report.ServiceConfig{})
	defer service.Close()
	handle, err := service.QueryBegin(t.Context(), report.SummaryOptions{DataDir: data, AcceptanceRoot: root,
		Discovery: &dc, By: aggregate.ByModel, AsOf: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}, true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := service.QueryEvents(t.Context(), handle.QueryID, query.EventFilter{})
	if err != nil || rows.Total != 18 {
		t.Fatalf("fixture event count: %d, %v", rows.Total, err)
	}
	want := map[string]string{"msg-acceptance-1": "0.0738", "msg-acceptance-5": "1.0884", "msg-acceptance-6": "2.176608",
		"msg-pricing-schedule-0": "0.015535", "msg-pricing-schedule-1": "0.003035"}
	for _, row := range rows.Rows {
		exact, ok := want[row.RecordID]
		if !ok {
			continue
		}
		if row.CostUSD == nil || row.CostUSD.String() != exact {
			t.Errorf("%s amount: want %s, got %v; breakdown: %+v", row.RecordID, exact, row.CostUSD, row.CostBreakdown)
		}
		delete(want, row.RecordID)
	}
	if len(want) != 0 {
		t.Fatalf("missing pricing fixture events: %v", want)
	}
}

func TestPricingFixturePartialThenCompleteServeIndependentLoopbackSources(t *testing.T) {
	server := newBusinessPricingFixture()
	defer server.server.Close()
	server.failOpenRouter.Store(true)
	client := server.server.Client()
	for i, item := range []struct {
		path string
		code int
	}{
		{"/modelsdev/api.json", http.StatusOK},
		{"/openrouter/api/v1/models", http.StatusServiceUnavailable},
		{"/openrouter/api/v1/models", http.StatusOK},
	} {
		if i == 2 {
			server.failOpenRouter.Store(false)
		}
		res, err := client.Get(server.server.URL + item.path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != item.code {
			t.Errorf("%s: status %d want %d", item.path, res.StatusCode, item.code)
		}
	}
	if server.modelsHits.Load() != 1 || server.routerHits.Load() != 2 || server.unexpectedHits.Load() != 0 {
		t.Fatal("loopback sources did not retain independent request counters")
	}
}

func TestCacheTiersFixtureMaterializesDistinctExactCosts(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data := filepath.Join(root, "tokenscope")
	if err := writeCacheTiersFixture(root, data); err != nil {
		t.Fatal(err)
	}
	service := report.NewService(report.ServiceConfig{})
	defer service.Close()
	dc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	handle, err := service.QueryBegin(t.Context(), report.SummaryOptions{
		DataDir: data, AcceptanceRoot: root, Discovery: &dc, By: aggregate.ByModel,
		AsOf: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := service.QueryEvents(t.Context(), handle.QueryID, query.EventFilter{})
	if err != nil || rows.Total != 2 {
		t.Fatalf("real parsed fixture rows: %+v, %v", rows, err)
	}
	val := make(map[string]string)
	for _, row := range rows.Rows {
		if row.RecordID == "" || row.CostUSD == nil || row.CacheWrite.String() != "2000000" {
			t.Fatalf("missing ID, cost or total: %+v", row)
		}
		val[row.RecordID] = row.CostUSD.String()
	}
	if val["m-tiers-known"] != "9.7695" || val["m-tiers-unknown"] != "7.5195" {
		t.Errorf("tier totals: %+v", val)
	}
}
