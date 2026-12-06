package pricing

import (
	"slices"
	"strings"
)

type OpenRouterPrice struct {
	Input      RateSpec `json:"input"`
	Output     RateSpec `json:"output"`
	CacheWrite RateSpec `json:"cache_write"`
	CacheRead  RateSpec `json:"cache_read"`
	Name       *string  `json:"name"`
}

// PricingEntry is a read-only display row, not a price candidate for
// estimate selection. Its rate specifications intentionally remain tri-state.
type PricingEntry struct {
	Prefix           string           `json:"prefix"`
	Name             *string          `json:"name"`
	Channel          *string          `json:"channel"`
	Input            RateSpec         `json:"input"`
	Output           RateSpec         `json:"output"`
	CacheWrite       RateSpec         `json:"cache_write"`
	CacheRead        RateSpec         `json:"cache_read"`
	BaseIncomplete   bool             `json:"base_incomplete"`
	Source           string           `json:"source"`
	Basis            *PricingBasis    `json:"basis"`
	Segments         []PriceSegment   `json:"segments,omitempty"`
	Schedules        []PriceSchedule  `json:"schedules,omitempty"`
	HasTieredPricing bool             `json:"has_tiered_pricing"`
	OpenRouter       *OpenRouterPrice `json:"openrouter"`
}

// Entries constructs the unsorted live price view. The OpenRouter
// comparison for a leaf always comes from a single matching row, chosen by
// original display ID then name so loading order doesn't splice rates.
func (p *Pricing) Entries() []PricingEntry {
	comparison := make(map[string]*Entry)
	count := 0
	for key, group := range p.byPrefix {
		count += len(group)
		for _, e := range group {
			if e.Tier != TierOpenRouter {
				continue
			}
			old := comparison[key]
			if old == nil || displayOrder(e, old) {
				comparison[key] = e
			}
		}
	}
	out := make([]PricingEntry, 0, count)
	for key, group := range p.byPrefix {
		for _, e := range group {
			b := e.Plan.Base
			row := PricingEntry{
				Prefix: e.Display, Name: cloneViewPointer(e.Name), Input: b.Input, Output: b.Output,
				CacheWrite: b.CacheWrite, CacheRead: b.CacheRead,
				BaseIncomplete: b.Input.IsUnknown() || b.Output.IsUnknown() || b.CacheWrite.IsUnknown() || b.CacheRead.IsUnknown(),
				Source:         viewSource(e.Tier), Basis: cloneViewPointer(e.Plan.Basis),
				Segments: cloneViewSegments(e.Plan.Segments), Schedules: cloneViewSchedules(e.Plan.Schedules),
				HasTieredPricing: len(e.Plan.Segments) != 0 || len(e.Plan.Schedules) != 0,
			}
			if channel, _, ok := strings.Cut(e.Display, "/"); ok {
				row.Channel = &channel
			}
			if or := comparison[key]; or != nil {
				r := or.Plan.Base
				row.OpenRouter = &OpenRouterPrice{Input: r.Input, Output: r.Output, CacheWrite: r.CacheWrite,
					CacheRead: r.CacheRead, Name: cloneViewPointer(or.Name)}
			}
			out = append(out, row)
		}
	}
	return out
}

func displayOrder(a, b *Entry) bool {
	if a.Display != b.Display {
		return a.Display < b.Display
	}
	if aName, bName := viewText(a.Name), viewText(b.Name); aName != bName {
		return aName < bName
	}
	return a.Tier < b.Tier
}

func viewText(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func viewSource(tier uint8) string {
	switch tier {
	case TierExternal:
		return "外置"
	case TierModelsDev:
		return "models.dev"
	default:
		return "OpenRouter"
	}
}

func cloneViewPointer[T any](s *T) *T {
	if s == nil {
		return nil
	}
	copy := *s
	return &copy
}

func cloneViewSegments(segments []PriceSegment) []PriceSegment {
	clone := slices.Clone(segments)
	for i := range clone {
		s := &clone[i]
		s.Label = cloneViewPointer(s.Label)
		s.MaxTokens = cloneViewPointer(s.MaxTokens)
		s.Prices.CacheWriteTiers = cloneViewPointer(s.Prices.CacheWriteTiers)
	}
	return clone
}

func cloneViewSchedules(schedules []PriceSchedule) []PriceSchedule {
	clone := slices.Clone(schedules)
	for i := range clone {
		s := &clone[i]
		s.Label = cloneViewPointer(s.Label)
		s.Timezone = cloneViewPointer(s.Timezone)
		s.Prices.CacheWriteTiers = cloneViewPointer(s.Prices.CacheWriteTiers)
		s.Segments = cloneViewSegments(s.Segments)
		s.Periods = slices.Clone(s.Periods)
		for i := range s.Periods {
			p := &s.Periods[i]
			p.Label = cloneViewPointer(p.Label)
			p.Weekdays = slices.Clone(p.Weekdays)
			p.Prices.CacheWriteTiers = cloneViewPointer(p.Prices.CacheWriteTiers)
		}
	}
	return clone
}

func (p *Pricing) countTier(tier uint8) int {
	total := 0
	for _, group := range p.byPrefix {
		for _, entry := range group {
			if entry.Tier == tier {
				total++
			}
		}
	}
	return total
}

func (p *Pricing) ModelsDevCount() int  { return p.countTier(TierModelsDev) }
func (p *Pricing) OpenRouterCount() int { return p.countTier(TierOpenRouter) }
func (p *Pricing) ExternalCount() int   { return p.countTier(TierExternal) }
