package persistentformat

import (
	"encoding/json"
	"strconv"

	"github.com/ywltby/tokenscope/internal/core/cache"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

// Format holds the six persisted-format versions in release metadata order.
type Format struct {
	CacheSchema      string `json:"cache_schema"`
	HistorySchema    string `json:"history_schema"`
	ParserRevision   string `json:"parser_revision"`
	IdentityRevision string `json:"identity_revision"`
	PricingIndex     string `json:"pricing_index"`
	SettingsFormat   string `json:"settings_format"`
}

// Current reads the authoritative constants for the persisted formats.
func Current() Format {
	return Format{
		CacheSchema:      cache.SchemaVersion,
		HistorySchema:    strconv.Itoa(history.SchemaVersion),
		ParserRevision:   strconv.Itoa(history.ParserRevision),
		IdentityRevision: strconv.Itoa(history.IdentityRevision),
		PricingIndex:     strconv.Itoa(pricing.IndexVersion),
		SettingsFormat:   strconv.Itoa(settings.SettingsFormatRevision),
	}
}

// ToJSON emits the compact, ordered release fingerprint.
func (f Format) ToJSON() string {
	data, err := json.Marshal(f)
	if err != nil {
		panic(err)
	}
	return string(data)
}
