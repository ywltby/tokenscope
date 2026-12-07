package pricing

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestOfficialPricingPrefersPublisherOverExpensiveChannels(t *testing.T) {
	for _, raw := range []string{"claude-opus-4-7", "anthropic/claude-opus-4.7", "relay/Claude_Opus_4_7"} {
		t.Run(raw, func(t *testing.T) {
			p := New()
			coreAdd(p, "relay/claude-opus-4-7", TierModelsDev, PriceRates{Input: coreRate(t, "90"), Output: coreRate(t, "100")})
			coreAdd(p, "anthropic/claude-opus-4-7", TierOpenRouter, PriceRates{Input: coreRate(t, "80"), Output: coreRate(t, "90")})
			coreAdd(p, "anthropic/claude-opus-4-7", TierExternal, PriceRates{Input: coreRate(t, "70"), Output: coreRate(t, "80")})
			coreAdd(p, "anthropic/claude-opus-4-7", TierModelsDev, PriceRates{Input: coreRate(t, "3"), Output: coreRate(t, "15")})
			used := model.TokenCounts{Input: 1_000_000, Output: 1_000_000}
			got := p.Estimate(raw, used, time.Unix(0, 0))
			coreWant(t, got, "18", "anthropic/claude-opus-4-7", MatchFull, true)
			if got.Matched.Source != "models.dev" || got.Matched.CandidateCount != 1 || !got.Matched.Official {
				t.Fatalf("official candidate pool = %+v", got.Matched)
			}
			rollup := p.EstimateRollup(raw, used, nil, nil)
			coreWant(t, rollup, "18", "anthropic/claude-opus-4-7", MatchFull, true)
			if !rollup.Matched.Official {
				t.Fatal("rollup lost official pricing basis")
			}
			if plan := p.Lookup(raw); plan == nil || plan.Plan.Base.Input.Value.String() != "3" {
				t.Fatalf("static lookup disagrees with official pricing: %+v", plan)
			}
		})
	}
}

func TestOfficialPricingKeepsMissingRatesInsteadOfBorrowing(t *testing.T) {
	p := New()
	coreAdd(p, "openai/gpt-5.4", TierModelsDev, PriceRates{Input: coreRate(t, "2")})
	coreAdd(p, "relay/gpt-5.4", TierModelsDev, PriceRates{Input: coreRate(t, "10"), Output: coreRate(t, "20"), CacheRead: coreRate(t, "1")})
	used := model.TokenCounts{Input: 1_000_000, Output: 1_000_000, CacheRead: 1_000_000}
	for _, got := range []*CostEstimate{p.Estimate("gpt-5.4", used, time.Unix(0, 0)), p.EstimateRollup("gpt-5.4", used, nil, nil)} {
		coreWant(t, got, "2", "openai/gpt-5.4", MatchFull, false)
		if got.Unknown.Output != 1_000_000 || !got.CachePriceZeroEstimated || got.Matched.CandidateCount != 1 {
			t.Fatalf("official missing rate semantics changed: %+v / %+v", got, got.Matched)
		}
	}
}

func TestOfficialPricingFallbackAndMatchBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, raw, low, high string
		tier                 uint8
	}{
		{"official_absent", "gpt-5.4", "relay/gpt-5.4", "other/gpt-5.4", TierModelsDev},
		{"publisher_unknown", "novel-model", "novel/novel-model", "relay/novel-model", TierModelsDev},
		{"provider_does_not_own_model", "claude-opus-4-7", "google/claude-opus-4-7", "relay/claude-opus-4-7", TierModelsDev},
		{"router_namespace_is_not_official", "gpt-5.4", "openai/gpt-5.4", "relay/gpt-5.4", TierOpenRouter},
		{"external_namespace_is_not_official", "gpt-5.4", "openai/gpt-5.4", "relay/gpt-5.4", TierExternal},
		{"unknown_provider_path", "gpt-5.4", "relay/openai/gpt-5.4", "other/gpt-5.4", TierModelsDev},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := New()
			coreAdd(p, tc.low, tc.tier, PriceRates{Input: coreRate(t, "2")})
			coreAdd(p, tc.high, TierModelsDev, PriceRates{Input: coreRate(t, "10")})
			used := model.TokenCounts{Input: 1_000_000}
			for _, got := range []*CostEstimate{p.Estimate(tc.raw, used, time.Unix(0, 0)), p.EstimateRollup(tc.raw, used, nil, nil)} {
				coreWant(t, got, "10", tc.high, MatchFull, true)
				if got.Matched.CandidateCount != 2 || got.Matched.Reason != "highest_complete_cost" || got.Matched.Official {
					t.Fatalf("fallback policy changed: %+v", got.Matched)
				}
			}
		})
	}
	p := New()
	coreAdd(p, "openai/gpt-5", TierModelsDev, PriceRates{Input: coreRate(t, "2")})
	coreAdd(p, "relay/gpt-5:free", TierModelsDev, PriceRates{Input: coreRate(t, "0")})
	coreAdd(p, "relay/gpt-5-special", TierModelsDev, PriceRates{Input: coreRate(t, "10")})
	used := model.TokenCounts{Input: 1_000_000}
	coreWant(t, p.Estimate("gpt-5:free", used, time.Unix(0, 0)), "0", "relay/gpt-5:free", MatchFull, true)
	coreWant(t, p.Estimate("gpt-5-special", used, time.Unix(0, 0)), "10", "relay/gpt-5-special", MatchFull, true)
	coreWant(t, p.Estimate("gpt-5-20261201", used, time.Unix(0, 0)), "2", "openai/gpt-5", MatchPrefix, true)
	if p.Estimate("gpt-500", used, time.Unix(0, 0)) != nil {
		t.Fatal("official priority crossed version boundary")
	}
}

func TestOfficialPricingRecognizesOnlyPublishersOwnAPIFamilies(t *testing.T) {
	for _, tc := range []struct {
		id       string
		official bool
	}{
		{"openai/gpt-5.4", true}, {"openai/o3-mini", true}, {"openai/o1", true}, {"openai/o4-mini", true}, {"openai/chat-latest", true},
		{"anthropic/Claude_Opus_4_7", true}, {"google/gemini-3-pro", true}, {"google/gemma-3-27b-it", true},
		{"google-vertex/gemini-3-pro", true}, {"xai/grok-4.5", true}, {"deepseek/deepseek-chat", true},
		{"moonshotai/kimi-k2.5", true}, {"moonshotai-cn/moonshot-v1-8k", true},
		{"minimax/MiniMax-M2.7", true}, {"minimax-cn/MiniMax-M2.7", true},
		{"zhipuai/glm-5.3", true}, {"zai/glm-5.3", true}, {"alibaba/qwen3.5-plus", true}, {"alibaba-cn/qwen-plus", true},
		{"alibaba/glm-5.3", false}, {"alibaba-cn/deepseek-chat", false}, {"google-vertex/claude-opus-4-7", false},
		{"openai-codex/gpt-5.4", false}, {"zhipuai-coding-plan/glm-5.3", false},
		{"relay/openai/gpt-5.4", false}, {"openai/relay/gpt-5.4", false}, {"x-ai/grok-4.5", false},
		{"alibaba/qwenish-1", false}, {"openai/gptish-1", false}, {"anthropic/claudelike-1", false},
		{"unknown/new-model", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			p := New()
			coreAdd(p, tc.id, TierModelsDev, PriceRates{Input: coreRate(t, "2")})
			leaf := modelid.Parse(tc.id).Leaf()
			coreAdd(p, "relay/"+leaf, TierModelsDev, PriceRates{Input: coreRate(t, "20")})
			got := p.Estimate(leaf, model.TokenCounts{Input: 1_000_000}, time.Unix(0, 0))
			want := "20"
			if tc.official {
				want = "2"
			}
			if got.Cost.String() != want || got.Matched.Official != tc.official {
				t.Fatalf("publisher API recognition: %+v / %+v; want cost=%s official=%t", got, got.Matched, want, tc.official)
			}
		})
	}
}

func TestOfficialPricingComparesOfficialRegionsAndPreservesZero(t *testing.T) {
	p := New()
	coreAdd(p, "moonshotai/kimi-k2.5", TierModelsDev, PriceRates{Input: coreRate(t, "2"), Output: coreRate(t, "8")})
	coreAdd(p, "moonshotai-cn/kimi-k2.5", TierModelsDev, PriceRates{Input: coreRate(t, "3"), Output: coreRate(t, "0")})
	coreAdd(p, "relay/kimi-k2.5", TierModelsDev, PriceRates{Input: coreRate(t, "20"), Output: coreRate(t, "80")})
	at := time.Unix(0, 0)
	coreWant(t, p.Estimate("kimi-k2.5", model.TokenCounts{Input: 1_000_000}, at), "3", "moonshotai-cn/kimi-k2.5", MatchFull, true)
	got := p.Estimate("kimi-k2.5", model.TokenCounts{Output: 1_000_000}, at)
	coreWant(t, got, "8", "moonshotai/kimi-k2.5", MatchFull, true)
	if got.Matched.CandidateCount != 2 || !got.Matched.Official {
		t.Fatalf("official regional pool: %+v", got.Matched)
	}
	p = New()
	coreAdd(p, "google/gemini-3-pro", TierModelsDev, PriceRates{Input: coreRate(t, "0")})
	coreAdd(p, "relay/gemini-3-pro", TierModelsDev, PriceRates{Input: coreRate(t, "20")})
	coreWant(t, p.Estimate("gemini-3-pro", model.TokenCounts{Input: 1_000_000}, at), "0", "google/gemini-3-pro", MatchFull, true)
	if !p.HasResolvableRates("gemini-3-pro") {
		t.Fatal("official zero price lost coverage")
	}
	p = New()
	coreAdd(p, "google/gemini-3-pro", TierModelsDev, PriceRates{})
	coreAdd(p, "relay/gemini-3-pro", TierModelsDev, PriceRates{Input: coreRate(t, "20")})
	if p.HasResolvableRates("gemini-3-pro") {
		t.Fatal("coverage borrowed reseller's rate despite official candidate")
	}
}

func TestOfficialPricingSurvivesIndexRestart(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	paths := SourcePaths{ModelsDev: filepath.Join(dir, "modelsdev.json")}
	portWritePriceFile(t, paths.ModelsDev, `{"v":4,"synced_at":"t","entries":[{"id":"openai/gpt-5.4","input":"2"},{"id":"relay/gpt-5.4","input":"20"}]}`)
	index := filepath.Join(dir, "pricing-index.json")
	cold := (&Loader{}).LoadCached(paths, index)
	warm := (&Loader{}).LoadCached(paths, index)
	if cold.CacheHit || !warm.CacheHit {
		t.Fatalf("not a cold/restart pair: %t / %t", cold.CacheHit, warm.CacheHit)
	}
	for _, loaded := range []LoadOutcome{cold, warm} {
		coreWant(t, loaded.Pricing.Estimate("gpt-5.4", model.TokenCounts{Input: 1_000_000}, time.Unix(0, 0)), "2", "openai/gpt-5.4", MatchFull, true)
	}
}

func TestOfficialPricingPreservesContextTiersAndRollupUncertainty(t *testing.T) {
	p := New()
	label := "long context"
	p.AddEntry(Entry{Display: "google/gemini-3-pro", Tier: TierModelsDev,
		Plan: PricePlan{Base: PriceRates{Input: coreRate(t, "2")},
			Segments: []PriceSegment{{Label: &label, MinTokens: 200_001, Prices: PriceRates{Input: coreRate(t, "4")}}}}})
	coreAdd(p, "relay/gemini-3-pro", TierModelsDev, PriceRates{Input: coreRate(t, "20")})
	for _, tc := range []struct {
		tokens uint64
		cost   string
	}{{200_000, "0.4"}, {200_001, "0.800004"}} {
		got := p.Estimate("gemini-3-pro", model.TokenCounts{Input: tc.tokens}, time.Unix(0, 0))
		coreWant(t, got, tc.cost, "google/gemini-3-pro", MatchFull, true)
		if !got.Matched.Official || (tc.tokens > 200_000 && (got.SegmentLabel == nil || *got.SegmentLabel != label)) {
			t.Fatalf("official context tier metadata: %+v", got)
		}
	}
	got := p.EstimateRollup("gemini-3-pro", model.TokenCounts{Input: 1_000_000}, nil, nil)
	if got.Complete || got.Unknown.Input != 1_000_000 || !got.Matched.Official {
		t.Fatalf("rollup borrowed reseller's constant rate or guessed request sizes: %+v", got)
	}
}
