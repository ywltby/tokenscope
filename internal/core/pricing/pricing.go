// Package pricing selects and evaluates exact-decimal pricing candidates.
package pricing

import (
	"fmt"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/catalog"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const (
	TierExternal uint8 = iota
	TierModelsDev
	TierOpenRouter
)

type Entry struct {
	Prefix  string
	Display string
	Name    *string
	Plan    PricePlan
	Tier    uint8
}

type Pricing struct {
	byPrefix map[string][]*Entry
	coverage modelid.CoverageIdentity
	stats    modelid.StatsGrouping
	catalog  *catalog.NameCatalog
}

func New() *Pricing {
	return &Pricing{byPrefix: make(map[string][]*Entry), catalog: catalog.Offline()}
}

func (p *Pricing) addEntry(entry Entry) {
	id := modelid.Parse(entry.Display)
	if id.IsEmptyKey() {
		return
	}
	if entry.Prefix == "" {
		entry.Prefix = id.LeafKey()
	}
	if p.byPrefix == nil {
		p.byPrefix = make(map[string][]*Entry)
	}
	p.byPrefix[entry.Prefix] = append(p.byPrefix[entry.Prefix], &entry)
}

// AddEntry adds a price candidate admitted by its validated source.
func (p *Pricing) AddEntry(entry Entry) { p.addEntry(entry) }

func tierName(tier uint8) string {
	switch tier {
	case TierExternal:
		return "external"
	case TierModelsDev:
		return "models.dev"
	default:
		return "openrouter"
	}
}

type MatchMode string

const (
	MatchFull                  MatchMode = "full"
	MatchFullVariantFallback   MatchMode = "full_variant_fallback"
	MatchPrefix                MatchMode = "prefix"
	MatchPrefixVariantFallback MatchMode = "prefix_variant_fallback"
)

type candidate struct {
	entry *Entry
	mode  MatchMode
}

type MatchedCandidate struct {
	RawKey                       string    `json:"raw_key"`
	Channel                      *string   `json:"channel"`
	Source                       string    `json:"source"`
	Official                     bool      `json:"official,omitempty"`
	MatchedKey                   string    `json:"matched_key"`
	MatchMode                    MatchMode `json:"match_mode"`
	CandidateCount               int       `json:"candidate_count"`
	Reason                       string    `json:"reason"`
	ScheduleLabel                *string   `json:"schedule_label"`
	ScheduleTimezone             *string   `json:"schedule_timezone"`
	RequestAt                    *string   `json:"request_at"`
	CompleteCandidateCount       int       `json:"complete_candidate_count"`
	IncompleteCandidateCount     int       `json:"incomplete_candidate_count"`
	IncompleteCandidatesExcluded int       `json:"incomplete_candidates_excluded"`
}

type CostLineKind string

const (
	CostInput        CostLineKind = "input"
	CostOutput       CostLineKind = "output"
	CostCacheWrite   CostLineKind = "cache_write"
	CostCacheRead    CostLineKind = "cache_read"
	CostCacheWrite5m CostLineKind = "cache_write_5m"
	CostCacheWrite1h CostLineKind = "cache_write_1h"
)

type CostLine struct {
	Kind      CostLineKind     `json:"kind"`
	Tokens    uint64           `json:"tokens"`
	UnitPrice *decimal.Decimal `json:"unit_price"`
	Subtotal  decimal.Decimal  `json:"subtotal"`
	Priced    bool             `json:"priced"`
	RateKind  RateKind         `json:"rate_kind"`
	Overflow  bool             `json:"overflow"`
}

type CostEstimate struct {
	Cost                        decimal.Decimal
	Unknown                     model.TokenCounts
	Complete                    bool
	Matched                     *MatchedCandidate
	BasisValue                  uint64
	Basis                       *PricingBasis
	SegmentLabel                *string
	Lines                       []CostLine
	ExcludedCandidateWarning    *string
	ExcludedIncompleteSchedules int
	CacheWriteSplitEstimated    bool
	CachePriceZeroEstimated     bool
}

func (e CostEstimate) CoversUsedTokens(used model.TokenCounts) bool {
	total := used.Total()
	return !total.IsZero() && e.Unknown.Total().Cmp(total) < 0
}

func (p *Pricing) collectCandidates(raw string) []candidate {
	return preferOfficial(p.matchCandidates(raw))
}

func (p *Pricing) matchCandidates(raw string) []candidate {
	id := modelid.Parse(raw)
	if id.IsEmptyKey() {
		return nil
	}
	byPrefix := p.byPrefix
	var out []candidate
	addGroup := func(key string, mode MatchMode) {
		for _, e := range byPrefix[key] {
			if mode == MatchPrefixVariantFallback && strings.Contains(e.Prefix, ":") {
				continue
			}
			out = append(out, candidate{entry: e, mode: mode})
		}
	}
	addGroup(id.LeafKey(), MatchFull)
	if len(out) != 0 {
		return out
	}
	variant, hasVariant := id.VariantKey()
	if hasVariant {
		addGroup(id.BaseKey(), MatchFullVariantFallback)
		if len(out) != 0 {
			return out
		}
	}
	boundaries := id.Boundaries()
	for i := len(boundaries) - 1; i >= 0; i-- {
		key := id.BasePrefix(boundaries[i])
		if hasVariant {
			key += ":" + variant
		}
		addGroup(key, MatchPrefix)
	}
	if len(out) == 0 && hasVariant {
		for i := len(boundaries) - 1; i >= 0; i-- {
			addGroup(id.BasePrefix(boundaries[i]), MatchPrefixVariantFallback)
		}
	}
	return out
}

func fullMatch(mode MatchMode) bool { return mode == MatchFull || mode == MatchFullVariantFallback }

func tieBetter(a, b candidate) bool {
	switch {
	case a.entry.Tier != b.entry.Tier:
		return a.entry.Tier < b.entry.Tier
	case fullMatch(a.mode) != fullMatch(b.mode):
		return fullMatch(a.mode)
	case len(a.entry.Prefix) != len(b.entry.Prefix):
		return len(a.entry.Prefix) > len(b.entry.Prefix)
	default:
		return a.entry.Display > b.entry.Display
	}
}

// EstimateForAgent applies source-specific wrappers only at lookup time.
func (p *Pricing) EstimateForAgent(agent model.AgentKind, raw string, tokens model.TokenCounts, at time.Time) *CostEstimate {
	if agent == model.CodeBuddyCLI {
		if id, ok := strings.CutPrefix(raw, "custom-local:"); ok && strings.TrimSpace(id) != "" {
			raw = strings.TrimSpace(id)
		}
	}
	if agent.IsUnknownModel(raw) {
		return nil
	}
	return p.Estimate(raw, tokens, at)
}

type candidateEstimate struct {
	candidate
	estimate CostEstimate
	schedule *PriceSchedule
}

func chooseRequestRule(c candidate, tokens model.TokenCounts, at time.Time, basis uint64) candidateEstimate {
	var best candidateEstimate
	rules := matchingTimeRules(&c.entry.Plan, at, basis)
	if len(rules) == 0 {
		return candidateEstimate{candidate: c, estimate: estimateEntry(c.entry, basis, tokens, nil)}
	}
	partial := 0
	for i := range rules {
		rule := &rules[i]
		est := estimateEntry(c.entry, basis, tokens, rule)
		if !est.Complete {
			partial++
		}
		if i == 0 || (est.Complete && !best.estimate.Complete) ||
			(est.Complete == best.estimate.Complete && est.Cost.Cmp(best.estimate.Cost) > 0) {
			best = candidateEstimate{candidate: c, estimate: est, schedule: rule.schedule}
		}
	}
	if best.estimate.Complete {
		best.estimate.ExcludedIncompleteSchedules = partial
	}
	return best
}

// Estimate prefers confirmed official channels within the first applicable
// match stage, falling back to all matching channels when none is recognized.
// Within that pool it selects the highest complete cost, or the highest partial
// cost if none is complete. Rates are never borrowed from a second candidate.
func (p *Pricing) Estimate(raw string, tokens model.TokenCounts, at time.Time) *CostEstimate {
	candidates := p.collectCandidates(raw)
	if len(candidates) == 0 {
		return nil
	}
	basis := tokens.PromptTokens()
	var best candidateEstimate
	var partial []candidateEstimate
	complete := 0
	for i, c := range candidates {
		est := chooseRequestRule(c, tokens, at, basis)
		if est.estimate.Complete {
			complete++
		} else {
			partial = append(partial, est)
		}
		cmp := est.estimate.Cost.Cmp(best.estimate.Cost)
		if i == 0 || (est.estimate.Complete && !best.estimate.Complete) ||
			(est.estimate.Complete == best.estimate.Complete && (cmp > 0 || (cmp == 0 && tieBetter(c, best.candidate)))) {
			best = est
		}
	}
	reason, excluded := "highest_partial_cost", 0
	if complete != 0 {
		reason, excluded = "highest_complete_cost", len(partial)
	}
	stamp := timeutil.FormatTimestampUTC(at)
	chosen := makeMatched(best.candidate, reason, len(candidates), complete, len(partial), excluded)
	chosen.RequestAt = &stamp
	if best.schedule != nil {
		chosen.ScheduleLabel, chosen.ScheduleTimezone = best.schedule.Label, best.schedule.Timezone
	}
	best.estimate.Matched = chosen
	if excluded > 0 {
		warning := excludedWarning(partial)
		best.estimate.ExcludedCandidateWarning = &warning
	}
	return &best.estimate
}

func makeMatched(c candidate, reason string, total, complete, incomplete, excluded int) *MatchedCandidate {
	e := c.entry
	out := &MatchedCandidate{
		RawKey: e.Display, Source: tierName(e.Tier), MatchedKey: e.Prefix, MatchMode: c.mode,
		Official:       officialCandidate(e),
		CandidateCount: total, Reason: reason, CompleteCandidateCount: complete,
		IncompleteCandidateCount: incomplete, IncompleteCandidatesExcluded: excluded,
	}
	if channel, _, ok := strings.Cut(e.Display, "/"); ok {
		out.Channel = &channel
	}
	return out
}

func excludedWarning(partial []candidateEstimate) string {
	names := make([]string, 0, len(partial))
	split := 0
	for _, c := range partial {
		names = append(names, c.entry.Display)
		if c.estimate.CacheWriteSplitEstimated {
			split++
		}
	}
	labels := strings.Join(names, "、")
	if split > 0 && split == len(partial) {
		return fmt.Sprintf("有 %d 个候选提供写入分档价，但事件缺少 5 分钟/1 小时写入分项，未参与主估算（%s）；实际写费可能更高", split, labels)
	}
	if split > 0 {
		return fmt.Sprintf("有 %d 个候选未参与主估算（%s）：%d 个因事件缺少 5 分钟/1 小时写入分项、%d 个因缺少价格；实际最高费用可能更高",
			len(partial), labels, split, len(partial)-split)
	}
	return fmt.Sprintf("有 %d 个候选因缺少价格未参与主估算（%s）；若其缺失分项有价，实际最高费用可能更高", len(partial), labels)
}
