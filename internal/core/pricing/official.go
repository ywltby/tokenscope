package pricing

import (
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/modelid"
)

// officialCandidate recognizes direct publisher API quotes in models.dev.
// Provider IDs and their own model families are deliberately explicit: hosts
// such as Alibaba and Vertex also sell other publishers' models. OpenRouter
// namespaces, external files and subscription plans do not prove direct API
// pricing. Unknown providers/families retain the highest-cost fallback.
// Evidence: https://github.com/anomalyco/models.dev/tree/dev/providers
// Reviewed 2026-12-07; this table carries identity rules, never prices.
func officialCandidate(e *Entry) bool {
	if e.Tier != TierModelsDev {
		return false
	}
	id := modelid.Parse(e.Display)
	provider, ok := id.Namespace()
	if !ok {
		return false
	}
	var families []string
	switch provider {
	case "openai":
		if id.BaseKey() == "chatlatest" {
			return true
		}
		families = []string{"gpt", "o1", "o3", "o4"}
	case "anthropic":
		families = []string{"claude"}
	case "google":
		families = []string{"gemini", "gemma"}
	case "google-vertex":
		families = []string{"gemini"}
	case "xai":
		families = []string{"grok"}
	case "deepseek":
		families = []string{"deepseek"}
	case "moonshotai", "moonshotai-cn":
		families = []string{"kimi", "moonshot"}
	case "minimax", "minimax-cn":
		families = []string{"minimax"}
	case "zhipuai", "zai":
		families = []string{"glm"}
	case "alibaba", "alibaba-cn":
		families = []string{"qwen"}
	default:
		return false
	}
	key := id.BaseKey()
	for _, family := range families {
		if key == family {
			return true
		}
		if !strings.HasPrefix(key, family) {
			continue
		}
		n := len(family)
		if (key[n] >= '0' && key[n] <= '9') || slices.Contains(id.Boundaries(), n) {
			return true
		}
	}
	return false
}

// preferOfficial is shared by request estimates, daily rate proofs, lookup
// and coverage. Selection happens after matching and before completeness or
// amount comparison, so missing official rates cannot borrow a reseller's.
func preferOfficial(candidates []candidate) []candidate {
	var official []candidate
	for _, c := range candidates {
		if officialCandidate(c.entry) {
			official = append(official, c)
		}
	}
	if len(official) != 0 {
		return official
	}
	return candidates
}
