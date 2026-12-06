package openrouter

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const testStamp = "2026-12-03T12:00:00+08:00[Asia/Shanghai]"

func TestOpenRouterRawPricesExactAndNormalizedSnapshot(t *testing.T) {
	body := `{"data":[
 {"id":"v/b","name":"B","pricing":{"prompt":0.1234567890123456790,"completion":"0.1234567890123456789","input_cache_read":" 0 ","input_cache_write":"  "}},
 {"id":"v/a","name":"A","pricing":{"prompt":0.1234567890123456789,"completion":"0.1234567890123456789","input_cache_read":0,"input_cache_write":null}},
 {"id":"v/convert","pricing":{"prompt":"0.00000014"}}
]}`
	got, report, err := ParseAPI([]byte(body), testStamp)
	if err != nil || report.Count != 3 || got.SyncedAt != testStamp || got.V != 2 || len(report.Diagnostics) != 0 {
		t.Fatalf("snapshot/report = %+v %+v, %v", got, report, err)
	}
	a, b := got.Entries[0], got.Entries[1]
	if a.ID != "v/a" || b.ID != "v/b" || a.Prompt.Cmp(*a.Completion) != 0 || a.Prompt.String() != "0.1234567890123456789" || b.Prompt.Cmp(*a.Prompt) <= 0 {
		t.Fatalf("raw prices or adjacent comparison changed: %+v %+v", a, b)
	}
	for _, e := range []SnapshotEntry{a, b} {
		if e.CacheRead == nil || !e.CacheRead.IsZero() || e.CacheWrite != nil {
			t.Errorf("unknown/free cache prices wrongly merged for %s: %+v", e.ID, e)
		}
	}
	scaled, err := PerMillion(*got.Entries[2].Prompt)
	if err != nil || scaled.String() != "0.14" {
		t.Errorf("per-million rate = %s, %v", scaled, err)
	}
	raw, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(raw), `"prompt":"0.1234567890123456789"`) || strings.Contains(string(raw), `"prompt":0.`) {
		t.Fatalf("snapshot didn't write exact decimal strings: %s %v", raw, err)
	}
	roundtrip, err := ParseSnapshot(raw)
	if err != nil || !reflect.DeepEqual(got, roundtrip) {
		t.Fatalf("snapshot roundtrip %v, %v", roundtrip, err)
	}
}

func TestOpenRouterOverridePreflightAndWarningOrder(t *testing.T) {
	body := `{"data":[
 {"id":"v/exact","pricing":{"prompt":0.1,"overrides":[
  {"min_prompt_tokens":200000.000000000001,"prompt":0.7},
  {"min_prompt_tokens":18446744073709551616,"prompt":0.8},
  {"min_prompt_tokens":"200000","prompt":0.7},
  {"min_prompt_tokens":2e5,"prompt":0.2},
  {"min_prompt_tokens":9007199254740993,"prompt":0.3,"utc_start":null},
  {"min_prompt_tokens":18446744073709551615,"prompt":0.4},
  {"min_prompt_tokens":200000,"prompt":0.9},
  {"min_prompt_tokens":1,"prompt":0,"utc_days":[]}
 ]}},
 {"id":"v/poisoned","name":"Still Named","pricing":{"prompt":0.5,"overrides":[{"utc_end":7,"min_prompt_tokens":-1,"completion":"-1"}]}},
 {"id":"v/bad-shape","name":"Also Named","pricing":false},
 {"id":99,"name":"Do not infer identifier"},
 {"id":"v/free","pricing":{"prompt":0,"completion":"0"}}
]}`
	got, report, err := ParseAPI([]byte(body), testStamp)
	if err != nil || report.Count != 2 || len(got.Names) != 2 || got.Names[0].ID != "v/bad-shape" || got.Names[1].ID != "v/poisoned" {
		t.Fatalf("bad rows didn't quarantine price only: %+v %+v %v", got, report, err)
	}
	override := got.Entries[0].Overrides
	if len(override) != 3 || override[0].MinPromptTokens != 200000 || override[0].Prompt.String() != "0.2" || override[1].MinPromptTokens != 9007199254740993 || override[2].MinPromptTokens != math.MaxUint64 {
		t.Fatalf("exact threshold and first duplicate = %+v", override)
	}
	var categories []string
	for _, d := range report.Diagnostics {
		categories = append(categories, d.Category)
	}
	want := []string{"override_invalid_threshold", "override_invalid_threshold", "override_invalid_threshold", "override_time_skipped", "duplicate_override_threshold", "invalid_price_rejected", "malformed_model", "malformed_model"}
	if !slices.Equal(categories, want) || len(report.Warnings) != len(want) || !strings.Contains(report.Warnings[5], "completion") || report.Diagnostics[7].Model != "#3" {
		t.Errorf("warning order/category/diagnostic evidence = %+v / %+v", report.Warnings, report.Diagnostics)
	}
	if got.Entries[1].Prompt == nil || !got.Entries[1].Prompt.IsZero() || len(got.CatalogEntries()) != 4 {
		t.Fatalf("explicit free/name-only evidence lost: %+v", got)
	}
}

func TestOpenRouterLoadOldNumericSnapshotWithoutFloat(t *testing.T) {
	snapshot, err := ParseSnapshot([]byte(`{"synced_at":"legacy","entries":[{"id":"a/b","prompt":0.1234567890123456789,"completion":5e-324,"cache_read":0}]}`))
	if err != nil || snapshot.V != 1 || snapshot.Entries[0].Prompt.String() != "0.1234567890123456789" || snapshot.Entries[0].Completion.String() != "5e-324" || snapshot.Entries[0].CacheRead == nil || !snapshot.Entries[0].CacheRead.IsZero() || snapshot.Entries[0].CacheWrite != nil {
		t.Fatalf("legacy prices = %+v, %v", snapshot, err)
	}
	for _, bad := range []string{`null`, `{}`, `{"synced_at":"x","entries":null}`, `{"synced_at":null,"entries":[]}`, `{"v":null,"synced_at":"x","entries":[]}`, `{"synced_at":"x","entries":[{"id":null}]}`} {
		if got, err := ParseSnapshot([]byte(bad)); err == nil {
			t.Errorf("invalid persisted schema accepted %s = %+v", bad, got)
		}
	}
}

func TestOpenRouterSyncOnlyPublishesValidLocalResponse(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "nested", "pricing-openrouter.json")
	if absent, err := LoadSnapshot(path); absent != nil || err != nil {
		t.Fatalf("missing layer = %+v, %v", absent, err)
	}
	const valid = `{"data":[{"id":"one/m","pricing":{"prompt":0.00000014}}]}`
	if report, err := SyncWithBody(path, []byte(valid), testStamp); err != nil || report.Count != 1 || report.Path != path || report.SyncedAt != testStamp {
		t.Fatalf("fixture sync = %+v %v", report, err)
	}
	initial, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"data":[true,{"id":5}]}`, `{"data":null}`, `{}`} {
		if _, err := SyncWithBody(path, []byte(bad), testStamp); err == nil {
			t.Fatalf("malformed response considered successful: %s", bad)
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
		_, _ = w.Write([]byte(`{"data":[{"id":"two/m","name":"New Model","pricing":{"prompt":"0.0000002"}}]}`))
	}))
	defer server.Close()
	if report, err := syncAt(context.Background(), path, server.URL, time.Second, testStamp); err != nil || report.Count != 1 {
		t.Fatalf("only local fetch = %+v %v", report, err)
	}
	loaded, err := LoadSnapshot(path)
	want, _ := decimal.ParseInput("0.0000002")
	if err != nil || len(loaded.Entries) != 1 || loaded.Entries[0].ID != "two/m" || loaded.Entries[0].Prompt.Cmp(want) != 0 {
		t.Fatalf("atomically published snapshot = %+v, %v", loaded, err)
	}
}
