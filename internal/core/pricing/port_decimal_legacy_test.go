package pricing

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func portDecimalRate(t *testing.T, p *Pricing, key, want string) {
	t.Helper()
	got := p.Lookup(key)
	if got == nil {
		t.Fatalf("no static price for %q", key)
	}
	portDecimalRateWire(t, got.Plan.Base.Input, want)
}

func portDecimalRateWire(t *testing.T, r RateSpec, want string) {
	t.Helper()
	got, err := json.Marshal(r)
	if err != nil || string(got) != "\""+want+"\"" || r.Kind != RateFixed {
		t.Fatalf("exact decimal rate wire=%s, err=%v, want string %s", got, err, want)
	}
}

// decimal_pricing_contract.rs:23. Both real exporters preserve near-adjacent
// number and string inputs; check durable normalized wire, not parser alone.
func TestPortDecimalPriceSyncKeepsDistinctRecordedValues(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	paths := SourcePaths{ModelsDev: filepath.Join(root, "models.json"), OpenRouter: filepath.Join(root, "router.json")}
	const or = `{"data":[{"id":"a/low","pricing":{"prompt":0.1234567890123456789}},{"id":"a/equal","pricing":{"prompt":"0.1234567890123456789"}},{"id":"a/high","pricing":{"prompt":0.1234567890123456790}},{"id":"a/scale","pricing":{"prompt":"0.00000014"}}]}`
	const md = `{"a":{"models":{"low":{"cost":{"input":0.1234567890123456789}},"equal":{"cost":{"input":"0.1234567890123456789"}},"high":{"cost":{"input":0.1234567890123456790}}}}}`
	if got, err := openrouter.SyncWithBody(paths.OpenRouter, []byte(or), "t"); err != nil || got.Count != 4 {
		t.Fatalf("router sync=%+v,%v", got, err)
	}
	if got, err := modelsdev.SyncWithBody(paths.ModelsDev, []byte(md), "t"); err != nil || got.Count != 3 {
		t.Fatalf("catalog sync=%+v,%v", got, err)
	}
	for _, src := range []struct{ path, field string }{
		{paths.OpenRouter, "prompt"}, {paths.ModelsDev, "input"},
	} {
		raw, err := os.ReadFile(src.path)
		if err != nil {
			t.Fatal(err)
		}
		var record struct {
			Entries []map[string]any `json:"entries"`
		}
		if err = json.Unmarshal(raw, &record); err != nil || len(record.Entries) < 3 {
			t.Fatalf("saved wire=%s,%v", raw, err)
		}
		for i, want := range []string{"0.1234567890123456789", "0.123456789012345679", "0.1234567890123456789"} {
			if got := record.Entries[i][src.field]; got != want {
				t.Errorf("saved %s [%d]=%v want %s", src.field, i, got, want)
			}
		}
	}
	portDecimalRate(t, Load(paths).Pricing, "scale", "0.14")
}

// decimal_pricing_contract.rs:70,135. Historical numeric subnormals retain
// their exact lexical exponent and do not throw away unrelated output rates.
func TestPortDecimalPriceSubnormalSnapshotAndExternal(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	paths := SourcePaths{External: filepath.Join(root, "pricing.toml"), ModelsDev: filepath.Join(root, "models.json"), OpenRouter: filepath.Join(root, "router.json")}
	portWritePriceFile(t, paths.External, `[[model]]
prefix='legacy'
input=1e-309
output=2
`)
	portWritePriceFile(t, paths.OpenRouter, `{"v":2,"synced_at":"t","entries":[{"id":"a/router-tiny","prompt":1e-309}]}`)
	portWritePriceFile(t, paths.ModelsDev, `{"v":4,"synced_at":"t","entries":[{"id":"b/dev-tiny","input":1e-309}]}`)
	got := Load(paths)
	if len(got.Warnings()) != 0 {
		t.Fatalf("legacy valid rates warned: %v", got.Warnings())
	}
	for _, tc := range []struct{ raw, want string }{{"router-tiny", "1e-303"}, {"dev-tiny", "1e-309"}, {"legacy", "1e-309"}} {
		portDecimalRate(t, got.Pricing, tc.raw, tc.want)
	}
	legacy := got.Pricing.Lookup("legacy")
	portDecimalRateWire(t, legacy.Plan.Base.Output, "2")
	coreWant(t, got.Pricing.Estimate("legacy", model.TokenCounts{Output: 1_000_000}, coreTime(t, "2026-10-01T00:00:00Z")), "2", "legacy", MatchFull, true)
}

// decimal_pricing_contract.rs:92. Inspection and runtime restoration are
// different. Even a matching signature never resurrects obsolete pricing.
func TestPortDecimalPriceOldNumericIndexInspectionDoesNotRestoreDeprecatedVersion(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	source, index := filepath.Join(dir, "pricing.toml"), filepath.Join(dir, "pricing-index.json")
	paths := SourcePaths{External: source}
	portWritePriceFile(t, source, `[[model]]
prefix='a/tiny'
input=2
`)
	sig := Load(paths).Signature
	encodedSig, err := json.Marshal(sig)
	if err != nil {
		t.Fatal(err)
	}
	const head = `{"v":11,"sig":`
	const tail = `,"synced_at":"t","entries":[{"prefix":"tiny","display":"a/tiny","tier":2,"plan":{"base":{"input":1e-309}}}]}`
	portWritePriceFile(t, index, head+string(encodedSig)+tail)
	parsed, err := LoadIndex(index)
	if err != nil || parsed == nil || parsed.V != 11 || len(parsed.Entries) != 1 || parsed.Entries[0].Plan == nil {
		t.Fatalf("historical plan cannot be inspected: %+v %v", parsed, err)
	}
	portDecimalRateWire(t, parsed.Entries[0].Plan.Base.Input, "1e-309")
	var cold Loader
	restored := cold.LoadCached(paths, index)
	if restored.CacheHit {
		t.Fatal("signature match accepted obsolete pricing")
	}
	portDecimalRate(t, restored.Pricing, "tiny", "2")
	saved, err := LoadIndex(index)
	if err != nil || saved == nil || saved.V != IndexVersion {
		t.Fatalf("current index not published: %+v %v", saved, err)
	}
}

// decimal_pricing_contract.rs:109. Raw USD/token acceptance bounds do not
// reject the legitimately larger amount in a persisted USD/M index.
func TestPortDecimalPriceIndexRestoresDerivedAmountBeyondRawRateBound(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	paths := SourcePaths{OpenRouter: filepath.Join(dir, "router.json")}
	const source = `{"data":[{"id":"a/large","pricing":{"prompt":1e305}}]}`
	if _, err := openrouter.SyncWithBody(paths.OpenRouter, []byte(source), "t"); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, "pricing-index.json")
	var initial, restarted Loader
	first := initial.LoadCached(paths, index)
	if first.CacheHit || len(first.Warnings()) != 0 {
		t.Fatalf("fresh=%+v", first)
	}
	portDecimalRate(t, first.Pricing, "large", "1e311")
	second := restarted.LoadCached(paths, index)
	if !second.CacheHit || len(second.Warnings()) != 0 {
		t.Fatalf("disk=%+v", second)
	}
	portDecimalRate(t, second.Pricing, "large", "1e311")
}

func TestPortDecimalPriceTOMLMixedNumericSpansAndExactWinner(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	paths := SourcePaths{External: filepath.Join(dir, "pricing.toml")}
	const body = `[[model]]
prefix='a/low'
input=0.1234567890123456789
[[model]]
prefix='a/high'
input=0.1234567890123456790
[[model]]
prefix='a/equal'
input='0.1234567890123456789'
[[model]]
prefix='a/bad'
input=nan
[[model]]
prefix='a/grouped'
input=1_000.5
[[model]]
prefix='a/radix'
input=0xAB_CD
output=0o20
cache_read=0b10000
[[model]]
prefix='a/exact-rank'
input=0.1234567890123456789
[[model]]
prefix='z/exact-rank'
input=0.1234567890123456790
`
	portWritePriceFile(t, paths.External, body)
	o := Load(paths)
	for _, tc := range []struct{ raw, want string }{{"low", "0.1234567890123456789"}, {"high", "0.123456789012345679"}, {"equal", "0.1234567890123456789"}, {"grouped", "1000.5"}, {"radix", "43981"}} {
		portDecimalRate(t, o.Pricing, tc.raw, tc.want)
	}
	radix := o.Pricing.Lookup("radix").Plan.Base
	portDecimalRateWire(t, radix.Output, "16")
	portDecimalRateWire(t, radix.CacheRead, "16")
	if o.Pricing.Lookup("bad") != nil {
		t.Fatal("invalid numeric rate still available")
	}
	coreWant(t, o.Pricing.Estimate("exact-rank", model.TokenCounts{Input: 1_000_000}, time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)), "0.123456789012345679", "z/exact-rank", MatchFull, true)
}
