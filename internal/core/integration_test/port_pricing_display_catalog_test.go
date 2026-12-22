package integration_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/catalog"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func modelCatalogFixture(t *testing.T, paths pricing.SourcePaths, md, or string) openrouter.SyncReport {
	t.Helper()
	const stamp = "2026-11-26T00:00:00Z"
	if md != "" {
		if _, err := modelsdev.SyncWithBody(paths.ModelsDev, []byte(md), stamp); err != nil {
			t.Fatal(err)
		}
	}
	if or == "" {
		return openrouter.SyncReport{}
	}
	res, err := openrouter.SyncWithBody(paths.OpenRouter, []byte(or), stamp)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func modelCatalogPaths(root string) pricing.SourcePaths {
	return pricing.SourcePaths{ModelsDev: filepath.Join(root, "modelsdev.json"), OpenRouter: filepath.Join(root, "openrouter.json")}
}

func modelCatalogGroups(t *testing.T, p *pricing.Pricing, names ...string) map[string]aggregate.Group {
	t.Helper()
	var events []model.UsageEvent
	for _, raw := range names {
		events = append(events, model.UsageEvent{
			TS: time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC), Agent: model.ClaudeCode, Model: raw,
			SessionID: "sess-display", Project: "/demo", RecordID: "rec-" + raw, InputTokens: 100, OutputTokens: 50,
		})
	}
	out, err := aggregate.Aggregate(events, aggregate.ByModel, time.UTC, p)
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string]aggregate.Group{}
	for _, group := range out.Groups {
		if group.Key != "合计" {
			groups[group.Key] = group
		}
	}
	if len(groups) != len(names) {
		t.Fatalf("details unexpectedly merged/rerouted: %+v", out)
	}
	return groups
}

func modelCatalogLabel(t *testing.T, groups map[string]aggregate.Group, key, label string) aggregate.Group {
	t.Helper()
	group, found := groups[key]
	if !found || group.Label == nil || *group.Label != label {
		t.Fatalf("group %q has wrong label, expected %q: %+v", key, label, groups)
	}
	return group
}

// Weak evidence keeps the full statistical identity but displays the raw leaf.
func TestPortDisplayCatalogAggregateOfficialAndWeakEvidence(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	paths := modelCatalogPaths(root)
	const full = "fireworks-ai/accounts/fireworks/routers/kimi-k3-spot"
	for _, tc := range []struct{ raw, key string }{{"kimi-k3-spot", "kimik3spot"}, {full, "fireworksai/accounts/fireworks/routers/kimik3spot"}} {
		p := pricing.New()
		r := p.DisplayNameResolutionFor(tc.raw)
		if r.Name != "" || r.Reason != catalog.SourceUnavailable {
			t.Fatalf("retired weak evidence must not be usable: %+v", r)
		}
		modelCatalogLabel(t, modelCatalogGroups(t, p, tc.raw), tc.key, "kimi-k3-spot")
	}
	for _, tc := range []struct{ target, name string }{{"moonshotai/kimi-k3", "Kimi K3"}, {"moonshotai/kimi-k3.1-pro", "Kimi K3.1 Pro"}} {
		md := `{"fireworks-ai":{"models":{"accounts/fireworks/routers/kimi-k3-spot":{"name":"Kimi Spot","canonical_model_id":"` +
			tc.target + `","cost":{"input":2.1,"output":10.5}}}}}`
		modelCatalogFixture(t, paths, md, "")
		p := pricing.Load(paths).Pricing
		for _, raw := range []string{"kimi-k3-spot", full} {
			if got, ok := p.DisplayNameForAgent(model.ClaudeCode, raw); !ok || got != tc.name {
				t.Errorf("verified current %s -> %q/%t, want %q", raw, got, ok, tc.name)
			}
		}
	}
	modelCatalogFixture(t, paths,
		`{"anthropic":{"models":{"claude-opus-5.5":{"name":"Synthetic Opus 5.5","cost":{"input":5,"output":25}}}}}`,
		`{"data":[{"id":"synthetic/claude-opus-5.5","name":"Synthetic Opus 5.5","pricing":{"prompt":"0.000006","completion":"0.000030"}}]}`,
	)
	p := pricing.Load(paths).Pricing
	for _, raw := range []string{"claude-opus-5-5", "anthropic/claude-opus-5-5"} {
		if got := p.DisplayNameResolutionFor(raw); got.Reason == catalog.ConflictingSources || got.Name != "Claude Opus 5.5" {
			t.Errorf("implicit relay took over %s: %+v", raw, got)
		}
	}
	modelCatalogLabel(t, modelCatalogGroups(t, p, "claude-opus-5-5"), "anthropic/claudeopus55", "Claude Opus 5.5")
}

// model_display_name_catalog.rs:951/1162. A name cannot substitute for a
// charge, and a cross-source identity conflict keeps the raw aggregation label.
func TestPortDisplayCatalogAggregateOrUnpricedAndRawCollision(t *testing.T) {
	paths := modelCatalogPaths(testutil.RecycledTempDir(t))
	modelCatalogFixture(t, paths, "{}", `{"data":[
		{"id":"lab/no-price-or-model","name":"Lab: No Price OR Model"},
		{"id":"lab/null-price-or-model","name":"Lab: Null Price OR Model","pricing":{}}]}`)
	p := pricing.Load(paths).Pricing
	if p.OpenRouterResolvableCount() != 0 {
		t.Fatal("unpriced names have rate evidence")
	}
	for _, tc := range []struct{ raw, key, name string }{
		{"no-price-or-model", "nopriceormodel", "Lab: No Price OR Model"},
		{"lab/no-price-or-model", "lab/nopriceormodel", "Lab: No Price OR Model"},
		{"null-price-or-model", "nullpriceormodel", "Lab: Null Price OR Model"},
	} {
		if got := p.DisplayNameResolutionFor(tc.raw); got.Name != tc.name || got.Reason != catalog.ResolvedOpenRouter {
			t.Fatalf("%s unexpected resolution: %+v", tc.raw, got)
		}
		if est := p.Estimate(tc.raw, model.TokenCounts{Input: 1000, Output: 500}, time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)); est != nil &&
			(!est.Cost.IsZero() || est.Complete || est.Unknown.Input != 1000 || est.Unknown.Output != 500) {
			t.Fatalf("%s a name became a price: %+v", tc.raw, est)
		}
		g := modelCatalogLabel(t, modelCatalogGroups(t, p, tc.raw), tc.key, tc.name)
		if !g.UnknownPricing || g.HasEstimatedCost {
			t.Errorf("%s unknown pricing information lost: %+v", tc.raw, g)
		}
	}
	modelCatalogFixture(t, paths,
		`{"vendor":{"models":{"priced-unnamed":{"cost":{"input":2,"output":4}}}},"author-a":{"models":{"ambig-m":{"name":"Author A","cost":{"input":1,"output":2}}}}}`,
		`{"data":[
		{"id":"vendor/priced-unnamed","name":"Vendor: Priced Unnamed","pricing":{"prompt":"0.000001","completion":"0.000002"}},
		{"id":"vendor/or-free-name","name":"Vendor: OR Unpriced Only"},
		{"id":"author-b/ambig-m","name":"Author B","pricing":{"prompt":"0.000001","completion":"0.000002"}}]}`)
	p = pricing.Load(paths).Pricing
	groups := modelCatalogGroups(t, p, "priced-unnamed", "or-free-name", "ambig-m")
	g := modelCatalogLabel(t, groups, "pricedunnamed", "Vendor: Priced Unnamed")
	if g.CostUSD.String() != "0.0004" || g.Tokens.Input.String() != "100" || g.Tokens.Output.String() != "50" {
		t.Errorf("display name altered group rate or usage: %+v", g)
	}
	g = modelCatalogLabel(t, groups, "orfreename", "Vendor: OR Unpriced Only")
	if !g.UnknownPricing || !g.CostUSD.IsZero() {
		t.Errorf("unpriced OR name has fabricated cost: %+v", g)
	}
	modelCatalogLabel(t, groups, "ambigm", "ambig-m")
}

// model_display_name_catalog.rs:1219. Cover sync diagnostics, rate exclusion,
// bare and full naming, report output and restarting from the actual index.
func TestPortDisplayCatalogAggregateMalformedRouterPrice(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	paths := modelCatalogPaths(root)
	out := modelCatalogFixture(t, paths,
		`{"publisher":{"models":{"recheck-model":{"cost":{"input":1,"output":2}}}},"openrouter":{"models":{"alt-org/recheck-alias":{"canonical_model_id":"publisher/recheck-model","cost":{"input":1,"output":2}}}}}`,
		`{"data":[
			{"id":"publisher/recheck-model","pricing":{"prompt":"0.000001","completion":"0.000002"}},
			{"id":"alt-org/recheck-alias","name":"Recheck Good Name","pricing":{"prompt":"0.000001","completion":"0.000002"}},
			{"id":"vendor/neg-priced","name":"Vendor Neg Priced","pricing":{"prompt":"-0.001","completion":"0.002"}},
			{"id":"vendor/nan-ov-priced","name":"Vendor NaN Override","pricing":{"prompt":"0.000001","completion":"0.000002","overrides":[{"min_prompt_tokens":100000,"prompt":"NaN","completion":"0.000004"}]}},
			{"id":"vendor/bad-shape-priced","name":"Vendor Bad Shape","pricing":"not-an-object"}]}`,
	)
	if out.Count != 2 || !strings.Contains(strings.Join(out.Warnings, "\n"), "vendor/neg-priced") {
		t.Fatalf("malformed rates must be rejected with diagnostics: %+v", out)
	}
	index := filepath.Join(root, "pricing-index.json")
	var initial, restarted pricing.Loader
	cold, warm := initial.LoadCached(paths, index), restarted.LoadCached(paths, index)
	if cold.CacheHit || !warm.CacheHit {
		t.Fatal("expected one cold build and one disk restore")
	}
	for _, p := range []*pricing.Pricing{cold.Pricing, warm.Pricing} {
		for _, raw := range []string{"publisher/recheck-model", "recheck-model"} {
			if r := p.DisplayNameResolutionFor(raw); r.Name != "Recheck Good Name" || r.Reason != catalog.ResolvedOpenRouter {
				t.Fatalf("unnamed exact entry blocked alias %s: %+v", raw, r)
			}
		}
		for _, tc := range []struct{ raw, name string }{{"neg-priced", "Vendor Neg Priced"}, {"nan-ov-priced", "Vendor NaN Override"}, {"bad-shape-priced", "Vendor Bad Shape"}} {
			for _, raw := range []string{tc.raw, "vendor/" + tc.raw} {
				if r := p.DisplayNameResolutionFor(raw); r.Name != tc.name || r.Reason != catalog.ResolvedOpenRouter {
					t.Errorf("invalid price discarded name for %s: %+v", raw, r)
				}
				if p.Estimate(raw, model.TokenCounts{Input: 1000, Output: 500}, time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)) != nil {
					t.Errorf("invalid OR price survived for %s", raw)
				}
			}
		}
		for _, entry := range p.Entries() {
			if strings.Contains(entry.Prefix, "negpriced") || strings.Contains(entry.Prefix, "nanovpriced") || strings.Contains(entry.Prefix, "badshapepriced") {
				t.Errorf("public price entries retained an invalid OR price: %+v", entry)
			}
		}
	}
	groups := modelCatalogGroups(t, cold.Pricing, "recheck-model", "neg-priced")
	modelCatalogLabel(t, groups, "recheckmodel", "Recheck Good Name")
	g := modelCatalogLabel(t, groups, "negpriced", "Vendor Neg Priced")
	if !g.UnknownPricing || g.HasEstimatedCost || !g.CostUSD.IsZero() {
		t.Errorf("named model with invalid negative price has fabricated cost: %+v", g)
	}
}

// The current-snapshot side of model_display_name_catalog.rs:577 uses actual
// sync, price matching, and aggregation; the synthetic historic alias positive
// control is independently exercised in the catalog package.
func TestPortDisplayCatalogAggregateUnusableCurrentClaims(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	paths := modelCatalogPaths(root)
	for _, claim := range []string{"", `"canonical_model_id":"relay/present-m",`, `"canonical_model_id":"publisher/new",`} {
		body := `{"relay":{"models":{"present-m":{` + claim + `"cost":{"input":1,"output":2}}}}}`
		modelCatalogFixture(t, paths, body, "")
		p := pricing.Load(paths).Pricing
		for _, raw := range []string{"relay/present-m", "Relay/Present_M", "relay/present.m", "present-m"} {
			if got := p.DisplayNameResolutionFor(raw); got.Name != "" {
				t.Fatalf("unusable current claim %q resolved %s: %+v", claim, raw, got)
			}
		}
		const raw = "relay/present-m"
		g := modelCatalogLabel(t, modelCatalogGroups(t, p, raw), "relay/presentm", "present-m")
		if g.CostUSD.String() != "0.0002" {
			t.Errorf("unusable declaration %q changed billing: %+v", claim, g)
		}
	}
}

func TestRoutedModelFallbackHonorsFullNamesAndConflicts(t *testing.T) {
	paths := modelCatalogPaths(testutil.RecycledTempDir(t))
	modelCatalogFixture(t, paths, `{
		"gateway":{"models":{
			"deepseek/deepseek-v4.1-flash":{"name":"Private Flash"},
			"copy-one":{"name":"gateway/copy-one"},
			"deepseek-v4.1-flash":{"name":"deepseek-v4.1-flash"}
		}},
		"alpha":{"models":{"x-sample":{"name":"Alpha sample"},"custom-42":{"name":"Custom 42"}}},
		"beta":{"models":{"x-sample":{"name":"Beta sample"}}}
	}`, "")
	p := pricing.Load(paths).Pricing
	for raw, label := range map[string]string{
		"gateway/deepseek/deepseek-v4.1-flash": "Private Flash",
		"gateway/copy-one":                     "copy-one",
		"outer/gateway/copy-one":               "copy-one",
		"gateway/deepseek-v4.1-flash":          "DeepSeek V4.1 Flash",
		"relay/alpha/x-sample":                 "Alpha sample",
		"relay/x-sample":                       "x-sample",
		"relay/custom-42":                      "Custom 42",
		"~router/custom-42":                    "custom-42",
	} {
		if got := aggregate.ModelLabel(p.StatsModelKey(raw), raw, p); got != label {
			t.Errorf("label %q = %q, want %q", raw, got, label)
		}
	}
}
