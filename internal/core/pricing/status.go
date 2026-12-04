package pricing

// PricingStatus is the read-only v0.11 pricing availability projection.
// Source availability requires a validated, resolvable rate, including an
// explicit zero. Raw counts only describe what was read.
type PricingStatus struct {
	ModelsDevAvailable   bool     `json:"modelsdevAvailable"`
	ModelsDevCount       int      `json:"modelsdevCount"`
	ModelsDevValidCount  int      `json:"modelsdevValidCount"`
	ModelsDevSyncedAt    *string  `json:"modelsdevSyncedAt"`
	OpenRouterAvailable  bool     `json:"openrouterAvailable"`
	OpenRouterValidCount int      `json:"openrouterValidCount"`
	ExternalCount        int      `json:"externalCount"`
	ExternalValidCount   int      `json:"externalValidCount"`
	HasAnyPricing        bool     `json:"hasAnyPricing"`
	NeedsSync            bool     `json:"needsSync"`
	Warnings             []string `json:"warnings"`
}

// LoadStatus reads only the supplied source paths. It neither writes an index
// nor fetches online pricing.
func LoadStatus(paths SourcePaths) PricingStatus {
	return Load(paths).Status()
}

// Status projects an existing load result without reading sources again.
func (o LoadOutcome) Status() PricingStatus {
	status := PricingStatus{
		ModelsDevCount:    o.RawModelsDevCount,
		ModelsDevSyncedAt: cloneViewPointer(o.ModelsDevSyncStamp),
		Warnings:          o.Warnings(),
	}
	if status.Warnings == nil {
		status.Warnings = []string{}
	}
	if o.Pricing != nil {
		status.ModelsDevValidCount = o.Pricing.ModelsDevResolvableCount()
		status.OpenRouterValidCount = o.Pricing.OpenRouterResolvableCount()
		status.ExternalCount = o.Pricing.ExternalCount()
		status.ExternalValidCount = o.Pricing.ExternalResolvableCount()
	}
	status.ModelsDevAvailable = status.ModelsDevValidCount != 0
	status.OpenRouterAvailable = status.OpenRouterValidCount != 0
	status.HasAnyPricing = status.ModelsDevAvailable || status.OpenRouterAvailable || status.ExternalValidCount != 0
	status.NeedsSync = !status.ModelsDevAvailable
	return status
}
