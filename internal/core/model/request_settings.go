package model

import "strings"

// RequestSettings describes the recorded request. Empty fields
// are unknown. Neither setting is part of request identity or pricing.
type RequestSettings struct {
	SpeedTier       string `json:"speed_tier,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// EffortIdentifier preserves new level names without accepting arbitrary text.
func EffortIdentifier(raw string) string {
	value := strings.TrimSpace(raw)
	if len(value) > 32 {
		return ""
	}
	for i, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && (r >= '0' && r <= '9' || r == '_' || r == '-') {
			continue
		}
		return ""
	}
	return value
}
