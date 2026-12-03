package modelsdev

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/testutil"
)

const testStamp = "2026-12-03T12:00:00+08:00[Asia/Shanghai]"

func TestModelsDevRawExactAndNameOnlyMetadata(t *testing.T) {
	body := `{"provider":{"name":"Not A Model Label","models":{
  "b":{"canonical_model_id":false,"cost":{"input":0.1234567890123456790,"output":"0.1234567890123456789"}},
  "a":{"name":"A","canonical_model_id":"author/a","cost":{"input":0.1234567890123456789,"output":"0.1234567890123456789","cache_read":0,"cache_write":null,"cache_write_5m":"0.4","cache_write_1h":0.5}},
  "only":{"name":"Name Only","canonical_model_id":"author/only"},
  "bad":{"name":"Rejected Price Still Has A Name","cost":{"input":"NaN"}}
 }}}`
	got, report, err := ParseAPI([]byte(body), testStamp)
	if err != nil || report.Count != 2 || got.SyncedAt != testStamp || got.V != 4 || len(report.Warnings) != 1 || report.Warnings[0].Category != "invalid_price_rejected" || !strings.Contains(report.Warnings[0].Detail, "input") {
		t.Fatalf("snapshot/report = %+v %+v, %v", got, report, err)
	}
	a, b := got.Entries[0], got.Entries[1]
	if a.ID != "provider/a" || b.ID != "provider/b" || a.Input.Cmp(*a.Output) != 0 || a.Input.String() != "0.1234567890123456789" || b.Input.Cmp(*a.Input) <= 0 || b.CanonicalModelID != nil || b.Name != nil {
		t.Fatalf("raw prices, ordering, or name metadata changed: %+v %+v", a, b)
	}
	if a.CacheRead == nil || !a.CacheRead.IsZero() || a.CacheWrite != nil || a.CacheWrite5m.String() != "0.4" || a.CacheWrite1h.String() != "0.5" {
		t.Errorf("unknown/free/N18 cache fields were merged: %+v", a)
	}
	if len(got.Names) != 2 || got.Names[0].ID != "provider/bad" || *got.Names[1].CanonicalModelID != "author/only" || len(got.CatalogEntries()) != 4 {
		t.Fatalf("name-only rows not isolated: %+v", got.Names)
	}
	raw, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(raw), `"input":"0.1234567890123456789"`) {
		t.Fatalf("snapshot didn't write exact decimal strings: %s %v", raw, err)
	}
	roundtrip, err := ParseSnapshot(raw)
	if err != nil || !reflect.DeepEqual(got, roundtrip) {
		t.Fatalf("snapshot roundtrip %v, %v", roundtrip, err)
	}
}

func TestModelsDevSegmentsStayExactAndKeepFirstEqualBoundary(t *testing.T) {
	body := `{"vendor":{"models":{
 "tiers":{"cost":{"input":1,"tiers":[
  {"tier":{"type":"context","size":200.000000000000000001},"input":9},
  {"tier":{"type":"context","size":18446744073709551615},"input":9},
  {"tier":{"type":"context","size":"200"},"input":9},
  {"tier":{"type":"context","size":2e2},"input":0.1234567890123456789,"cache_write_1h":"0.7"},
  {"tier":{"type":"context","size":200},"input":8},
  {"tier":{"type":"context","size":9007199254740993},"input":3},
  {"tier":{"type":"daily","size":2},"input":"not validated for unsupported tiers"}
 ],"context_over_200k":{"input":"0.1234567890123456789"}}},
 "old":{"cost":{"input":3,"context_over_200k":{"input":4,"cache_read":0}}},
 "dirty":{"name":"Dirty with retained name","cost":{"tiers":[{"tier":{"type":"context","size":12},"output":-2}]}}
 }}}`
	got, report, err := ParseAPI([]byte(body), testStamp)
	if err != nil || report.Count != 2 || len(got.Names) != 1 || got.Names[0].ID != "vendor/dirty" {
		t.Fatalf("invalid tier price should reject model but keep name: %+v %+v %v", got, report, err)
	}
	old, current := got.Entries[0].Segments, got.Entries[1].Segments
	if len(old) != 1 || old[0].MinTokens != 200001 || old[0].CacheRead == nil || !old[0].CacheRead.IsZero() || old[0].MaxTokens != nil {
		t.Errorf("legacy over_200k segment = %+v", old)
	}
	if len(current) != 2 || current[0].MinTokens != 201 || *current[0].MaxTokens != 9007199254740994 || current[0].Input.String() != "0.1234567890123456789" || current[0].CacheWrite1h.String() != "0.7" || current[1].MinTokens != 9007199254740994 || current[1].MaxTokens != nil || *current[0].Label != ">200" {
		t.Fatalf("exact inclusive/exclusive context thresholds = %+v", current)
	}
	var categories []string
	for _, w := range report.Warnings {
		categories = append(categories, w.Category)
	}
	want := []string{"invalid_price_rejected", "invalid_tier_size", "invalid_tier_size", "invalid_tier_size", "non_context_tier", "duplicate_tier_size", "over200k_compatible"}
	if !slices.Equal(categories, want) || report.Warnings[len(report.Warnings)-1].ForSummary {
		t.Errorf("tier diagnostics = %+v, want %v (last debug-only)", report.Warnings, want)
	}
}

func TestModelsDevSnapshotLegacyDisplayAndCacheRead(t *testing.T) {
	raw := `{"synced_at":"old","entries":[{"id":"v/m","name":"Old Provider","canonical_model_id":2,"input":0.1234567890123456789,"output":5e-324,"cache_read":0,"cache_write":0.1}],"names":[{"id":"v/n","name":"Old Provider"}]}`
	got, err := ParseSnapshot([]byte(raw))
	if err != nil || got.V != 2 || got.Entries[0].Name != nil || got.Names[0].Name != nil || got.Entries[0].CanonicalModelID != nil {
		t.Fatalf("legacy name metadata leaked: %+v %v", got, err)
	}
	e := got.Entries[0]
	if e.Input.String() != "0.1234567890123456789" || e.Output.String() != "5e-324" || e.CacheRead != nil || e.CacheWrite.String() != "0.1" {
		t.Errorf("legacy price compatibility = %+v", e)
	}
	fixture := filepath.Join("..", "..", "..", "crates", "tokenscope-core", "tests", "fixtures", "modelsdev", "snapshot-golden.json")
	golden, err := LoadSnapshot(fixture)
	if err != nil || golden == nil || len(golden.Entries) < 3 || golden.Entries[0].Segments[0].MinTokens != 272001 {
		t.Errorf("pinned numeric snapshot read failed: %+v %v", golden, err)
	}
}

func TestModelsDevSyncFailurePreservesAtomicSnapshot(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "nested", "pricing-modelsdev.json")
	const valid = `{"v":{"models":{"m":{"cost":{"input":0.1234567890123456789}}}}}`
	if report, err := SyncWithBody(path, []byte(valid), testStamp); err != nil || report.Count != 1 || report.Path != path {
		t.Fatalf("fixture sync = %+v %v", report, err)
	}
	initial, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`null`, `{"v":null}`, `{"v":{"models":null}}`, `{"v":{"models":{"x":{"name":88}}}}`, `{"v":{"models":{"x":{"cost":{"tiers":[{"input":1}]}}}}}`} {
		if _, err := SyncWithBody(path, []byte(bad), testStamp); err == nil {
			t.Fatalf("malformed source considered successful: %s", bad)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !slices.Equal(initial, after) {
		t.Fatalf("failed response replaced source snapshot: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "tokenscope" {
			t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		_, _ = w.Write([]byte(`{"second":{"models":{"new":{"name":"New","cost":{"input":"0.14"}}}}}`))
	}))
	defer server.Close()
	if report, err := syncAt(context.Background(), path, server.URL, time.Second, testStamp); err != nil || report.Count != 1 {
		t.Fatalf("only local fetch = %+v %v", report, err)
	}
	loaded, err := LoadSnapshot(path)
	if err != nil || len(loaded.Entries) != 1 || loaded.Entries[0].ID != "second/new" || loaded.Entries[0].Input.String() != "0.14" {
		t.Fatalf("atomically published snapshot = %+v, %v", loaded, err)
	}
}
