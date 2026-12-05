package pricing

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func eqRow(raw, input string) string {
	return fmt.Sprintf("[[model]]\nprefix=%q\ninput=%s\n", raw, input)
}

func TestPortModelEquivalencePricesFullBoundaryAndVariants(t *testing.T) {
	at := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	input := model.TokenCounts{Input: 1_000_000}
	spellings := []string{"claude-opus-5-5", "claude-opus-5.5", "Claude_Opus_5_5"}
	for _, raw := range spellings {
		p := portLoadN18(t, eqRow(raw, "3.0")+"output=15.0\ncache_write=3.75\ncache_read=0.3\n")
		for _, query := range spellings {
			q := p.Estimate(query, input, at)
			coreWant(t, q, "3", raw, MatchFull, true)
			if !q.Unknown.Total().IsZero() || q.Matched.CandidateCount != 1 {
				t.Fatalf("%s -> %s: %+v", raw, query, q)
			}
		}
	}
	p := portLoadN18(t, eqRow("vendorA/opus-5.5", "1.0")+eqRow("vendorB/opus-5.5-20261010", "9.0"))
	coreWant(t, p.Estimate("opus5.5-20261010", input, at), "9", "vendorB/opus-5.5-20261010", MatchFull, true)
	p = portLoadN18(t, eqRow("gpt-5", "1.0")+eqRow("gpt-50", "9.0"))
	coreWant(t, p.Estimate("gpt-50", input, at), "9", "gpt-50", MatchFull, true)
	coreWant(t, p.Estimate("gpt-50-20260101", input, at), "9", "gpt-50", MatchPrefix, true)
	for _, raw := range []string{"gpt-500", "gpt5x"} {
		if p.Estimate(raw, input, at) != nil {
			t.Fatalf("no component break at %s", raw)
		}
	}
	p = portLoadN18(t, eqRow("opus-5.5", "3.0")+eqRow("opus-5.5:free", "0.0")+eqRow("opus-5.5:thinking", "9.0"))
	if p.Estimate("opus550", input, at) != nil {
		t.Fatal("unbounded suffix matched base")
	}
	coreWant(t, p.Estimate("opus-5.5-20260101", input, at), "3", "opus-5.5", MatchPrefix, true)
	coreWant(t, p.Estimate("opus55", input, at), "3", "opus-5.5", MatchFull, true)
	coreWant(t, p.Estimate("opus5-5:free", input, at), "0", "opus-5.5:free", MatchFull, true)
	coreWant(t, p.Estimate("Opus_5.5:THINKING", input, at), "9", "opus-5.5:thinking", MatchFull, true)
	coreWant(t, p.Estimate("opus55:mystery", input, at), "3", "opus-5.5", MatchFullVariantFallback, true)
}

// model_name_equivalence.rs:210,246,270,310. Equal keys still retain each
// independent candidate. Comparison table values are never mixed with estimates.
func TestPortModelEquivalenceCollisionPolicyAndComparison(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	paths := SourcePaths{External: filepath.Join(dir, "ext.toml"), ModelsDev: filepath.Join(dir, "modelsdev.json"), OpenRouter: filepath.Join(dir, "openrouter.json")}
	portWritePriceFile(t, paths.External, eqRow("vendorA/opus-5.5", "3.0"))
	portWritePriceFile(t, paths.ModelsDev, `{"v":3,"synced_at":"t","entries":[{"id":"vendorB/opus5_5","name":null,"input":4.0,"output":40.0}]}`)
	portWritePriceFile(t, paths.OpenRouter, `{"v":2,"synced_at":"t","entries":[{"id":"vendorC/opus55","name":"Opus 55","prompt":0.000005,"completion":0.00005}]}`)
	at := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	input := model.TokenCounts{Input: 1_000_000}
	est := Load(paths).Pricing.Estimate("Opus.55", input, at)
	coreWant(t, est, "5", "vendorC/opus55", MatchFull, true)
	if est.Matched.CandidateCount != 3 || est.Matched.Source != "openrouter" ||
		est.Matched.Channel == nil || *est.Matched.Channel != "vendorC" {
		t.Fatalf("collisions dropped or switched candidate identity: %+v", est.Matched)
	}
	a, b := eqRow("vendorA/opus-5.5", "2.0"), eqRow("vendorB/opus_5_5", "2.0")
	for _, rows := range []string{a + b, b + a} {
		est := portLoadN18(t, rows).Estimate("opus55", input, at)
		coreWant(t, est, "2", "vendorB/opus_5_5", MatchFull, true)
		if est.Matched.CandidateCount != 2 {
			t.Fatalf("tie discarded a candidate: %+v", est.Matched)
		}
	}
	for _, tc := range []struct {
		channel, defined, cost string
		kind                   RateKind
	}{
		{"vendorA", "", "3", RateSameAsInput}, {"vendorB", "", "0", RateUnknown},
		{"vendorA", "cache_read=0.3\n", "0.3", RateFixed},
	} {
		body := eqRow("vendorA/opus-5.5", "3.0") + tc.defined + "[[model_policy]]\nprefix='opus5-5'\nchannel='" + tc.channel + "'\ncache_read='same_as_input'\n"
		portWritePriceFile(t, paths.External, body)
		loaded := Load(SourcePaths{External: paths.External})
		if got := len(loaded.Warnings()); got != 0 && (tc.kind != RateUnknown || got != 1 || !strings.Contains(loaded.Warnings()[0], "没有命中任何候选")) {
			t.Fatalf("unexpected model policy diagnostic: %+v", loaded.Warnings())
		}
		est := loaded.Pricing.Estimate("opus5.5", model.TokenCounts{CacheRead: 1_000_000}, at)
		coreWant(t, est, tc.cost, "vendorA/opus-5.5", MatchFull, tc.kind != RateUnknown)
		for _, line := range est.Lines {
			if line.Kind == CostCacheRead && line.RateKind != tc.kind {
				t.Fatalf("model policy misclassified resolved cache read: %+v", line)
			}
		}
		if (est.Unknown.CacheRead == 1_000_000) != (tc.kind == RateUnknown) {
			t.Fatalf("unexpected policy bucket result: %+v", est)
		}
	}
	const prefix = `{"v":2,"synced_at":"t","entries":[`
	const first = `{"id":"vendorA/opus_5_5","name":"A Name","prompt":5.0,"completion":50.0}`
	const second = `{"id":"vendorB/opus-5.5","name":"B Name","prompt":4.0,"completion":40.0}`
	portWritePriceFile(t, paths.External, eqRow("vendorE/opus-55", "3"))
	for _, rows := range []string{first + "," + second, second + "," + first} {
		portWritePriceFile(t, paths.OpenRouter, prefix+rows+"]}")
		q := portTableRow(t, Load(SourcePaths{External: paths.External, OpenRouter: paths.OpenRouter}).Pricing, "vendorE/opus-55", "外置").OpenRouter
		if q == nil || q.Name == nil || *q.Name != "A Name" {
			t.Fatalf("comparison must use stable full entry: %+v", q)
		}
		portFixedViewPrice(t, q.Input, "5000000")
		portFixedViewPrice(t, q.Output, "50000000")
	}
}

func TestPortModelEquivalenceRebuildRejectsEmptyAndLegacyKeys(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	external := filepath.Join(dir, "ext.toml")
	index := filepath.Join(dir, "idx.json")
	paths := SourcePaths{External: external}
	portWritePriceFile(t, external, eqRow("vendorA/gpt-5.6", "4.0"))
	at := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	input := model.TokenCounts{Input: 1_000_000}
	var initial, rebuild, warm, second Loader
	cold := initial.LoadCached(paths, index)
	coreWant(t, cold.Pricing.Estimate("gpt-5.6-sol", input, at), "4", "vendorA/gpt-5.6", MatchPrefix, true)
	old, err := LoadIndex(index)
	if err != nil || old == nil || len(old.Entries) != 1 {
		t.Fatalf("missing seed index: %+v / %v", old, err)
	}
	old.V = 8
	old.Entries[0].Prefix = "gpt-5-6"
	if err = SaveIndex(index, *old); err != nil {
		t.Fatal(err)
	}
	now := rebuild.LoadCached(paths, index)
	coreWant(t, now.Pricing.Estimate("gpt-5.6-sol", input, at), "4", "vendorA/gpt-5.6", MatchPrefix, true)
	if now.CacheHit || !strings.Contains(now.Signature, fmt.Sprintf("rules:%d", IndexVersion)) {
		t.Fatalf("legacy should be discarded: %+v", now)
	}
	current, err := LoadIndex(index)
	if err != nil || current == nil || current.V != IndexVersion || len(current.Entries) != 1 || current.Entries[0].Prefix != "gpt56" {
		t.Fatalf("legacy key was not normalized after rebuild: %+v / %v", current, err)
	}
	bad := coreRate(t, "3.0").Value
	current.Entries = append(current.Entries, IndexEntry{Prefix: "", Display: "provider/-._", Tier: TierExternal, Input: &bad})
	if err = SaveIndex(index, *current); err != nil {
		t.Fatal(err)
	}
	recovered := warm.LoadCached(paths, index)
	if recovered.CacheHit || !strings.Contains(strings.Join(recovered.Warnings(), "\n"), "为空") {
		t.Fatalf("current index bypassed empty normalized model guard: %+v", recovered)
	}
	coreWant(t, recovered.Pricing.Estimate("gpt-5.6-sol", input, at), "4", "vendorA/gpt-5.6", MatchPrefix, true)
	fixed, err := LoadIndex(index)
	if err != nil || fixed == nil || len(fixed.Entries) != 1 || fixed.Entries[0].Display == "provider/-._" {
		t.Fatalf("reconstructed index still includes rejected key: %+v / %v", fixed, err)
	}
	portWritePriceFile(t, external, eqRow("provider/-._", "3.0")+eqRow("provider/ok-1", "1.0"))
	rebuilt := second.LoadCached(paths, index)
	if rebuilt.CacheHit || rebuilt.Signature == recovered.Signature || rebuilt.Pricing.Estimate("provider/-._", input, at) != nil ||
		!strings.Contains(strings.Join(rebuilt.Warnings(), "\n"), "归一后为空") {
		t.Fatalf("change of source or rejection lacked revision/diagnostic: %+v", rebuilt)
	}
	coreWant(t, rebuilt.Pricing.Estimate("provider/ok-1", input, at), "1", "provider/ok-1", MatchFull, true)
}

func TestPortModelEquivalenceColdWarmRestartAndSamePathRevision(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	paths := SourcePaths{External: filepath.Join(dir, "ext.toml")}
	index := filepath.Join(dir, "idx.json")
	firstBody := eqRow("vendorA/claude-opus-5.5", "3.0") + "output=15.0\n"
	portWritePriceFile(t, paths.External, firstBody)
	at := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	input := model.TokenCounts{Input: 1_000_000}
	var fresh, after Loader
	a := fresh.LoadCached(paths, index)
	b := after.LoadCached(paths, index)
	if a.CacheHit || !b.CacheHit || a.Signature != b.Signature || !strings.Contains(b.Signature, fmt.Sprintf("rules:%d", IndexVersion)) {
		t.Fatalf("unmodified sources changed between cold and restore: %+v / %+v", a, b)
	}
	coreWant(t, a.Pricing.Estimate("claude-opus-5-5", input, at), "3", "vendorA/claude-opus-5.5", MatchFull, true)
	coreWant(t, b.Pricing.Estimate("claude-opus-5.5", input, at), "3", "vendorA/claude-opus-5.5", MatchFull, true)
	portWritePriceFile(t, paths.External, strings.Replace(firstBody, "input=3.0", "input=3.5", 1))
	c := after.LoadCached(paths, index)
	if c.CacheHit || c.Signature == b.Signature {
		t.Fatalf("same-path source change masked by stale revision: %+v", c)
	}
	coreWant(t, c.Pricing.Estimate("claude-opus-5-5", input, at), "3.5", "vendorA/claude-opus-5.5", MatchFull, true)
}
