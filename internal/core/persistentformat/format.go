package persistentformat

import "encoding/json"

// Format holds the six persisted-format versions in release metadata order.
type Format struct {
	CacheSchema      string `json:"cache_schema"`
	HistorySchema    string `json:"history_schema"`
	ParserRevision   string `json:"parser_revision"`
	IdentityRevision string `json:"identity_revision"`
	PricingIndex     string `json:"pricing_index"`
	SettingsFormat   string `json:"settings_format"`
}

// Current reports the versions inherited from the v0.11.0 Rust baseline.
func Current() Format {
	return Format{
		CacheSchema:      "12",
		HistorySchema:    "6",
		ParserRevision:   "3",
		IdentityRevision: "1",
		PricingIndex:     "12",
		SettingsFormat:   "4",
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
