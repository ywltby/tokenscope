package model

// CodexSettings describes the request recorded by the client. Empty fields
// are unknown. Neither setting is part of request identity or pricing.
type CodexSettings struct {
	SpeedTier       string `json:"speed_tier,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}
