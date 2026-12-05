package pricing

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func portWritePriceFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// pricing_source_policy.rs:225,254,275,319 — independent status projection
// for rejected, unknown, explicit-free, and restart states.
func TestPortPricingStatusUsesValidatedEntries(t *testing.T) {
	const mdRejected = `{"v":3,"synced_at":"t","entries":[{"id":"prov/a","name":null,"input":-1.0,"output":2.0},{"id":"prov/b","name":null,"input":1.0,"output":-2.0},{"id":"prov/c","name":null,"input":0.0,"output":0.0,"cache_read":-9.0}]}`
	const mdUnknown = `{"v":3,"synced_at":"t","entries":[{"id":"prov/unknown-model","name":null}]}`
	const mdZero = `{"v":3,"synced_at":"t","entries":[{"id":"prov/free-model","name":null,"input":0.0,"output":0.0}]}`
	const mdMixed = `{"v":3,"synced_at":"t","entries":[{"id":"prov/ok","name":null,"input":1.0,"output":2.0},{"id":"prov/bad","name":null,"input":-3.0,"output":2.0},{"id":"prov/unknown","name":null}]}`
	for _, tc := range []struct {
		name, body string
		raw, valid int
		wantReject bool
	}{
		{"rejected", mdRejected, 3, 0, true},
		{"unknown", mdUnknown, 1, 0, false},
		{"explicit_free", mdZero, 1, 1, false},
		{"mixed", mdMixed, 3, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testutil.RecycledTempDir(t)
			paths := SourcePaths{External: filepath.Join(dir, "pricing.toml"), ModelsDev: filepath.Join(dir, "pricing-modelsdev.json"), OpenRouter: filepath.Join(dir, "pricing-openrouter.json")}
			portWritePriceFile(t, paths.ModelsDev, tc.body)
			direct := LoadStatus(paths)
			wantAvailable := tc.valid > 0
			if direct.ModelsDevCount != tc.raw || direct.ModelsDevValidCount != tc.valid ||
				direct.ModelsDevAvailable != wantAvailable || direct.HasAnyPricing != wantAvailable || direct.NeedsSync == wantAvailable ||
				direct.ModelsDevSyncedAt == nil || *direct.ModelsDevSyncedAt != "t" ||
				direct.OpenRouterAvailable || direct.OpenRouterValidCount != 0 || direct.ExternalCount != 0 || direct.ExternalValidCount != 0 {
				t.Fatalf("status=%+v; want raw=%d valid=%d available=%t and sync stamp t", direct, tc.raw, tc.valid, wantAvailable)
			}
			if tc.wantReject && !slices.ContainsFunc(direct.Warnings, func(s string) bool { return strings.Contains(s, "非法单价") }) {
				t.Fatalf("negative rate rejection not visible: %+v", direct.Warnings)
			}
			index := filepath.Join(dir, "pricing-index.json")
			var cold, restarted Loader
			before := cold.LoadCached(paths, index)
			after := restarted.LoadCached(paths, index)
			if before.CacheHit || !after.CacheHit || after.Pricing.ModelsDevResolvableCount() != tc.valid ||
				after.Status().ModelsDevValidCount != direct.ModelsDevValidCount {
				t.Fatalf("cache rebuild/read cannot change admitted entries:\n%+v\n%+v", before, after)
			}
			if tc.name == "explicit_free" {
				est := after.Pricing.Estimate("prov/free-model", model.TokenCounts{Input: 1_000_000, Output: 500_000, CacheRead: 100_000}, time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC))
				if est == nil || !est.Cost.IsZero() || est.Complete || !est.CachePriceZeroEstimated || est.Unknown.CacheRead != 0 {
					t.Fatalf("explicit-free available source must still disclose missing cache quote: %+v", est)
				}
			}
			if tc.name == "mixed" {
				if err := os.Mkdir(paths.External, 0700); err != nil {
					t.Fatal(err)
				}
				degraded := LoadStatus(paths)
				if !degraded.ModelsDevAvailable || degraded.ModelsDevValidCount != 1 ||
					!slices.ContainsFunc(degraded.Warnings, func(s string) bool { return strings.Contains(s, "读取失败") && strings.Contains(s, "pricing.toml") }) {
					t.Fatalf("external failure masked healthy models.dev: %+v", degraded)
				}
			}
		})
	}
}

func TestPortPricingStatusWireAndSupplementOnly(t *testing.T) {
	no := LoadStatus(SourcePaths{})
	b, err := json.Marshal(no)
	const zeroWire = `{"modelsdevAvailable":false,"modelsdevCount":0,"modelsdevValidCount":0,"modelsdevSyncedAt":null,"openrouterAvailable":false,"openrouterValidCount":0,"externalCount":0,"externalValidCount":0,"hasAnyPricing":false,"needsSync":true,"warnings":[]}`
	if err != nil || string(b) != zeroWire {
		t.Fatalf("status wire = %s, %v", b, err)
	}
	absent := Load(SourcePaths{})
	for _, raw := range []string{"gpt-5.6-sol", "claude-sonnet-4-5", "grok-4"} {
		if absent.Pricing.Lookup(raw) != nil || absent.Pricing.HasResolvableRates(raw) || absent.Pricing.Estimate(raw, model.TokenCounts{Input: 1}, time.Time{}) != nil {
			t.Errorf("unconfigured source guessed a built-in price for %s", raw)
		}
	}
	dir := testutil.RecycledTempDir(t)
	paths := SourcePaths{External: filepath.Join(dir, "pricing.toml"), OpenRouter: filepath.Join(dir, "pricing-openrouter.json")}
	portWritePriceFile(t, paths.External, "[[model]]\nprefix='prov/out'\ninput=0\n")
	portWritePriceFile(t, paths.OpenRouter, `{"v":2,"synced_at":"t","entries":[{"id":"prov/router","name":null,"prompt":0.000001,"completion":0.000002}]}`)
	st := LoadStatus(paths)
	if !st.HasAnyPricing || !st.NeedsSync || !st.OpenRouterAvailable || st.OpenRouterValidCount != 1 ||
		st.ExternalCount != 1 || st.ExternalValidCount != 1 || st.ModelsDevAvailable || st.ModelsDevSyncedAt != nil {
		t.Fatalf("fallback availability must not mask missing primary source: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "pricing-index.json")); !os.IsNotExist(err) {
		t.Fatalf("read-only status created an index: %v", err)
	}
}

func TestPortPricingReadFailureKeepsUnderlyingSourceHealthy(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	external := filepath.Join(dir, "pricing.toml")
	paths := SourcePaths{External: external, ModelsDev: filepath.Join(dir, "pricing-modelsdev.json")}
	const policy = "[[model_policy]]\nprefix='gpt-5.4'\ncache_read='same_as_input'\n"
	const snap = `{"v":3,"synced_at":"t","entries":[{"id":"zenmux/gpt-5.4","name":null,"input":4.0,"output":20.0}]}`
	absent := Load(SourcePaths{External: external})
	if absent.ExternalHealth.Health != SourceNotFound || len(absent.Warnings()) != 0 || !absent.Cacheable {
		t.Fatalf("optional absent source: %+v", absent)
	}
	portWritePriceFile(t, external, policy)
	portWritePriceFile(t, paths.ModelsDev, snap)
	index := filepath.Join(dir, "pricing-index.json")
	var loader Loader
	loaded := loader.LoadCached(paths, index)
	original, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	denied := loader.loadCached(paths, index, func(path string) ([]byte, error) {
		if path == external {
			return nil, fs.ErrPermission
		}
		return os.ReadFile(path)
	})
	warnings := denied.Warnings()
	if denied.CacheHit || denied.Cacheable || denied.ExternalHealth.Health != SourceReadFailed || len(warnings) != 1 ||
		!strings.Contains(warnings[0], "读取失败") || !strings.Contains(warnings[0], "pricing.toml") ||
		!strings.Contains(strings.ToLower(warnings[0]), "permission") || denied.Pricing.ModelsDevResolvableCount() != 1 {
		t.Fatalf("failure hidden, cached or propagated into healthy fallback: %+v", denied)
	}
	if got := denied.Pricing.byPrefix["gpt54"][0].Plan.Base.CacheRead; !got.IsUnknown() {
		t.Fatalf("missing external policy did not restore unknown rate: %v", got)
	}
	var restarted Loader
	for _, back := range []LoadOutcome{loader.LoadCached(paths, index), restarted.LoadCached(paths, index)} {
		if !back.CacheHit || back.Signature != loaded.Signature || len(back.Warnings()) != 0 ||
			back.Pricing.byPrefix["gpt54"][0].Plan.Base.CacheRead.Kind != RateSameAsInput {
			t.Fatalf("same metadata recovery failed: %+v", back)
		}
	}
	after, err := os.ReadFile(index)
	if err != nil || string(after) != string(original) {
		t.Fatal("failure overwrote healthy index", err)
	}
	invalid := filepath.Join(dir, "binary-pricing.toml")
	portWritePriceFile(t, invalid, string([]byte{255, 254, 0, 1}))
	bad := Load(SourcePaths{External: invalid})
	if bad.ExternalHealth.Health != SourceReadFailed || bad.Cacheable ||
		!slices.ContainsFunc(bad.Warnings(), func(w string) bool { return strings.Contains(w, "UTF-8") && strings.Contains(w, "binary-pricing.toml") }) {
		t.Fatalf("invalid UTF-8 was accepted or classified as warning-free absence: %+v", bad)
	}
}

// pricing_source_policy.rs:101,134,160. Static source priority is independent
// of actual request pricing. PricingView keeps its localized source labels.
func TestPortPricingSourcePrecedenceAndLabels(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	paths := SourcePaths{External: filepath.Join(root, "pricing.toml"), ModelsDev: filepath.Join(root, "modelsdev.json"), OpenRouter: filepath.Join(root, "openrouter.json")}
	portWritePriceFile(t, paths.External, "[[model]]\nprefix='prov/x'\ninput=99\noutput=199\ncache_write=0\ncache_read=0\n")
	portWritePriceFile(t, paths.ModelsDev, `{"v":3,"synced_at":"t","entries":[{"id":"prov/x","name":null,"input":1.0,"output":2.0,"cache_read":0.1,"cache_write":0.2},{"id":"prov/y","name":null,"input":1.0,"output":2.0},{"id":"prov/quote-cost","name":null,"input":1.0,"output":2.0}]}`)
	portWritePriceFile(t, paths.OpenRouter, `{"v":2,"synced_at":"t","entries":[{"id":"prov/y","name":null,"prompt":0.000009,"completion":0.000019},{"id":"prov/quote-cost","name":null,"prompt":0.000009,"completion":0.000019},{"id":"prov/only-or","name":null,"prompt":0.000003,"completion":0.000004}]}`)
	out := Load(paths)
	if len(out.Warnings()) != 0 {
		t.Fatalf("fixture load: %v", out.Warnings())
	}
	for _, tt := range []struct{ raw, input, output string }{
		{"prov/x", "99", "199"}, {"prov/y", "1", "2"}, {"prov/only-or", "3", "4"},
	} {
		found := out.Pricing.Lookup(tt.raw)
		if found == nil || found.Plan.Base.Input.Value.String() != tt.input || found.Plan.Base.Output.Value.String() != tt.output {
			t.Errorf("static lookup %s = %+v, want exact %s/%s", tt.raw, found, tt.input, tt.output)
		}
	}
	tokens := model.TokenCounts{Input: 1_000_000, Output: 1_000_000}
	for _, tt := range []struct{ raw, cost, source string }{
		{"prov/x", "298", "external"}, {"prov/y", "28", "openrouter"}, {"prov/only-or", "7", "openrouter"}, {"prov/quote-cost", "28", "openrouter"},
	} {
		got := out.Pricing.Estimate(tt.raw, tokens, time.Time{})
		coreWant(t, got, tt.cost, tt.raw, MatchFull, true)
		if got.Matched.Source != tt.source {
			t.Errorf("quote %s source=%q want %q", tt.raw, got.Matched.Source, tt.source)
		}
	}
	wantSources := map[string]bool{"外置": false, "models.dev": false, "OpenRouter": false}
	for _, entry := range out.Pricing.Entries() {
		if _, ok := wantSources[entry.Source]; !ok {
			t.Errorf("unexpected source label %q", entry.Source)
		}
		wantSources[entry.Source] = true
	}
	for source, seen := range wantSources {
		if !seen {
			t.Errorf("missing source label %q", source)
		}
	}
	if IndexVersion < 3 {
		t.Fatal("source policy must invalidate builtin index versions")
	}
}

// Match ranking is shared with request tie-breaks, but a static quote follows
// it even if candidates would not tie for a concrete request.
func TestPortPricingStaticLookupTieAndPlanIsolation(t *testing.T) {
	p := New()
	coreAdd(p, "old/alias", TierOpenRouter, PriceRates{Input: coreRate(t, "91")})
	coreAdd(p, "a/alias", TierModelsDev, PriceRates{Input: coreRate(t, "92")})
	basis := PromptTokens
	app := WholeRequest
	label := "original"
	zone := "UTC"
	day := []string{"mon"}
	makePlan := func(amount string) PricePlan {
		return PricePlan{Basis: &basis, Application: &app,
			Base:     PriceRates{Input: coreRate(t, amount), CacheWriteTiers: &CacheWriteTiers{FiveMin: coreRate(t, "3"), OneHour: coreRate(t, "4")}},
			Segments: []PriceSegment{{Label: &label, MinTokens: 1, Prices: PriceRates{Input: coreRate(t, "9")}}},
			Schedules: []PriceSchedule{{Label: &label, Timezone: &zone, Periods: []SchedulePeriod{
				{Label: &label, Weekdays: day, StartTime: "01:00", EndTime: "02:00"},
			}, Segments: []PriceSegment{{Label: &label, MinTokens: 1, Prices: PriceRates{Input: coreRate(t, "11")}}}}}}
	}
	p.AddEntry(Entry{Display: "b/alias", Tier: TierModelsDev, Plan: makePlan("2")})
	p.AddEntry(Entry{Display: "b/alias", Tier: TierModelsDev, Plan: makePlan("5")})
	q := p.Lookup("alias")
	if q == nil || q.Plan.Base.Input.Value.String() != "2" {
		t.Fatalf("equal rank must keep earlier entry, same tier must prefer greater display ID; got %+v", q)
	}
	*q.Plan.Basis = InputTokens
	*q.Plan.Application = "modified"
	q.Plan.Base.CacheWriteTiers.FiveMin = coreRate(t, "99")
	*q.Plan.Segments[0].Label = "not original"
	*q.Plan.Schedules[0].Label = "not original"
	*q.Plan.Schedules[0].Timezone = "America/New_York"
	*q.Plan.Schedules[0].Periods[0].Label = "not original"
	q.Plan.Schedules[0].Periods[0].Weekdays[0] = "sun"
	*q.Plan.Schedules[0].Segments[0].Label = "not original"
	detached := p.Lookup("alias")
	if *detached.Plan.Basis != PromptTokens || *detached.Plan.Application != WholeRequest || detached.Plan.Base.CacheWriteTiers.FiveMin.Value.String() != "3" ||
		*detached.Plan.Segments[0].Label != "original" || *detached.Plan.Schedules[0].Label != "original" ||
		*detached.Plan.Schedules[0].Timezone != "UTC" || *detached.Plan.Schedules[0].Periods[0].Label != "original" ||
		detached.Plan.Schedules[0].Periods[0].Weekdays[0] != "mon" || *detached.Plan.Schedules[0].Segments[0].Label != "original" {
		t.Fatalf("caller altered shared static quote state: %+v", detached.Plan)
	}
	if p.Lookup("alias:free") == nil || p.Lookup("alias-20260808") == nil ||
		p.Lookup("alias:") == nil || p.Lookup("!!!") != nil {
		t.Fatalf("static lookup not using defined match boundaries")
	}
	if p.Lookup("aliasx") != nil {
		t.Fatal("prefix without component boundary must not match")
	}
}
