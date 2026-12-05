package report

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPricingViewCapturesPathsStampsExactPriceRowsAndWarnings(t *testing.T) {
	temp := testutil.RecycledTempDir(t)
	ext := filepath.Join(temp, "pricing.toml")
	md := filepath.Join(temp, "pricing-modelsdev.json")
	or := filepath.Join(temp, "pricing-openrouter.json")
	for file, body := range map[string]string{
		ext: "[[model]]\nprefix = \"x\"\ninput = 0.1234567890123456789\n[[model]]\nprefix = \"bad\"\ninput = nan\n",
		md:  "{\"v\":4,\"synced_at\":\"\",\"entries\":[{\"id\":\"publisher/x\",\"input\":\"0.1234567890123456789\"}]}",
		or:  "{\"v\":2,\"synced_at\":\"2026-12-01T04:00:00Z\",\"entries\":[{\"id\":\"alternate/x\",\"prompt\":\"0.00000014\"}]}",
	} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	view, err := PricingViewFor(context.Background(), SummaryOptions{DataDir: temp, AcceptanceRoot: temp})
	if err != nil {
		t.Fatal(err)
	}
	if view.Path != ext || view.ModelsDevPath != md || view.OpenRouterPath != or ||
		view.ModelsDevCount != 1 || view.OpenRouterCount != 1 || view.ExternalCount != 1 ||
		view.ModelsDevSyncedAt == nil || *view.ModelsDevSyncedAt != "" ||
		view.OpenRouterSyncedAt == nil || *view.OpenRouterSyncedAt != "2026-12-01T04:00:00Z" ||
		len(view.Entries) != 3 || len(view.Warnings) != 1 || !strings.Contains(view.Warnings[0], "bad") {
		t.Fatalf("price view absent or incorrect metadata: %+v", view)
	}
	data, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	switch raw := string(data); {
	case !strings.Contains(raw, "\"input\":\"0.1234567890123456789\""):
		t.Fatalf("external/MD Decimal changed: %s", raw)
	case !strings.Contains(raw, "\"input\":\"0.14\""):
		t.Fatalf("OR USD/M rate changed: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(temp, "history.db")); !os.IsNotExist(err) {
		t.Fatalf("pricing read touched unrelated history store: %v", err)
	}
}

func TestPricingViewMissingStampsAndAcceptancePathRejection(t *testing.T) {
	temp := testutil.RecycledTempDir(t)
	scope := filepath.Join(temp, "owned")
	if err := os.Mkdir(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	view, err := PricingViewFor(context.Background(), SummaryOptions{DataDir: scope, AcceptanceRoot: scope})
	if err != nil || view.ModelsDevSyncedAt != nil || view.OpenRouterSyncedAt != nil {
		t.Fatalf("missing view= %+v, %v", view, err)
	}
	raw, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(raw), "\"entries\":[]") || !strings.Contains(string(raw), "\"warnings\":[]") {
		t.Fatalf("empty view should retain wire arrays: %s, %v", raw, err)
	}
	outside := filepath.Join(temp, "outside-pricing.toml")
	if err := os.WriteFile(outside, []byte("[[model]]\nprefix=\"must-not-read\"\ninput=9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PricingViewFor(context.Background(), SummaryOptions{DataDir: scope, AcceptanceRoot: scope,
		PricingPaths: pricing.SourcePaths{External: outside}}); err == nil {
		t.Fatal("price read accepted a sibling outside acceptance")
	}
}
