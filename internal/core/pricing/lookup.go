package pricing

// ModelPrice is a detached static price plan, without any request-level basis
// value, schedule decision, or estimated amount.
type ModelPrice struct {
	Plan PricePlan
}

// Lookup returns the best-ranked static plan in the official-first candidate
// pool. Source precedence applies within that pool even when quotes differ.
// Use Estimate to price concrete usage.
func (p *Pricing) Lookup(raw string) *ModelPrice {
	var best candidate
	for _, c := range p.collectCandidates(raw) {
		if best.entry == nil || tieBetter(c, best) {
			best = c
		}
	}
	if best.entry == nil {
		return nil
	}
	plan := best.entry.Plan
	plan.Basis = cloneViewPointer(plan.Basis)
	plan.Application = cloneViewPointer(plan.Application)
	plan.Base.CacheWriteTiers = cloneViewPointer(plan.Base.CacheWriteTiers)
	plan.Segments = cloneViewSegments(plan.Segments)
	plan.Schedules = cloneViewSchedules(plan.Schedules)
	return &ModelPrice{Plan: plan}
}
