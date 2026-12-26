package pricing

import (
	"github.com/ywltby/tokenscope/internal/core/catalog"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

// CanonicalModelIdentity returns the CCS coverage key, independent of model
// statistics and display naming.
func (p *Pricing) CanonicalModelIdentity(raw string) string {
	return p.coverage.CanonicalIdentityKey(raw)
}

func (p *Pricing) StatsModelKey(raw string) string {
	key := p.stats.KeyFor(raw)
	if base, ok := p.nameCatalog().CanonicalModelKey(key); ok {
		return base
	}
	return key
}

// FallbackModelLabel is intentionally independent of the statistics key.
func (p *Pricing) FallbackModelLabel(raw string) string {
	return p.nameCatalog().RouteLabel(raw)
}

func (p *Pricing) UsageModelKey(agent model.AgentKind, raw string, missing bool) string {
	if (agent == model.Qoder || agent == model.QoderCN) && (!missing || agent.HasModelLabel(raw, missing)) {
		return modelid.RouteKey(raw)
	}
	if (agent == model.MiMo || agent == model.OpenCode || agent == model.Qoder || agent == model.QoderCN) && missing {
		return modelid.MissingKey
	}
	key := p.StatsModelKey(raw)
	if agent == model.MiMo || agent == model.OpenCode {
		switch key {
		case "":
			return modelid.MiMoLiteralKey(raw)
		case model.UnknownModel, model.CodexUnknownModel:
			// Other applications reserve these spellings for missing IDs.
			// Only the statistics key is tagged, never the pricing input.
			return modelid.MiMoLiteralKey(key)
		}
	}
	return key
}

// StatsAliasesTo returns only explicit dynamic aliases of a normalized
// statistics key.
func (p *Pricing) StatsAliasesTo(key string) []string { return p.stats.AliasesTo(key) }

func (p *Pricing) nameCatalog() *catalog.NameCatalog {
	if p.catalog == nil {
		return catalog.Offline()
	}
	return p.catalog
}

// OwnCatalogNameFor ignores aliases and statistics mapping. Aggregate labels
// use it before considering relationships and snapshot-derived names.
func (p *Pricing) OwnCatalogNameFor(raw string) (string, bool) {
	return p.nameCatalog().OwnCatalogName(raw)
}

func (p *Pricing) DisplayNameResolutionFor(raw string) catalog.Resolution {
	base, _ := p.stats.ConfirmedBaseFor(raw)
	return p.nameCatalog().Resolve(raw, base)
}

func (p *Pricing) DisplayNameForAgent(agent model.AgentKind, raw string) (string, bool) {
	base, _ := p.stats.ConfirmedBaseFor(raw)
	return p.nameCatalog().NameForAgent(agent, raw, base)
}

func ratesHaveExplicitPrice(r *PriceRates) bool {
	return r.Input.Kind == RateFixed || r.Output.Kind == RateFixed ||
		r.CacheWrite.Kind == RateFixed || r.CacheRead.Kind == RateFixed
}

// Both per-model status and aggregate source counters use the baseline
// resolvable rate path. It doesn't infer chargeability from a match alone,
// estimate-zero policy, or cache-write split tariffs alone.
func planHasResolvableRatePath(plan *PricePlan) bool {
	if ratesHaveExplicitPrice(&plan.Base) || (plan.Base.CacheRead.Kind == RateSameAsInput && !plan.Base.Input.IsUnknown()) {
		return true
	}
	for i := range plan.Segments {
		if ratesHaveExplicitPrice(&plan.Segments[i].Prices) {
			return true
		}
	}
	for i := range plan.Schedules {
		s := &plan.Schedules[i]
		if ratesHaveExplicitPrice(&s.Prices) {
			return true
		}
		for j := range s.Periods {
			if ratesHaveExplicitPrice(&s.Periods[j].Prices) {
				return true
			}
		}
	}
	return false
}

// HasResolvableRates reports whether any candidate in the first applicable
// match stage has an explicit rate path.
func (p *Pricing) HasResolvableRates(raw string) bool {
	for _, c := range p.collectCandidates(raw) {
		if planHasResolvableRatePath(&c.entry.Plan) {
			return true
		}
	}
	return false
}

func (p *Pricing) resolvableCount(tier uint8) int {
	count := 0
	for _, entries := range p.byPrefix {
		for _, e := range entries {
			if e.Tier == tier && planHasResolvableRatePath(&e.Plan) {
				count++
			}
		}
	}
	return count
}

func (p *Pricing) ModelsDevResolvableCount() int  { return p.resolvableCount(TierModelsDev) }
func (p *Pricing) OpenRouterResolvableCount() int { return p.resolvableCount(TierOpenRouter) }
func (p *Pricing) ExternalResolvableCount() int   { return p.resolvableCount(TierExternal) }
