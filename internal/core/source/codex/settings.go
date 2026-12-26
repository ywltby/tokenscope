package codex

import (
	"encoding/json"
	"strings"
)

// A complete thread snapshot omits a cleared service tier. A turn context
// commonly omits it even when Fast is active, but owns its own effort.
func (s *scanState) observeSettings(fields map[string]json.RawMessage, snapshot bool) {
	raw, present := fields["service_tier"]
	// A partial update with only an effort is not a tier reset.
	_, hasModel := nonemptyString(fields["model"])
	if present || snapshot && hasModel {
		tier, _ := asString(raw)
		switch strings.ToLower(strings.TrimSpace(tier)) {
		case "priority", "fast":
			s.settings.SpeedTier = "Fast"
		case "ultrafast":
			s.settings.SpeedTier = "Ultrafast"
		case "default", "standard":
			s.settings.SpeedTier = "Standard"
		default:
			s.settings.SpeedTier = ""
			if snapshot && absent(raw) {
				s.settings.SpeedTier = "Standard"
			}
		}
	}
	effort, found := recordedEffort(fields)
	if !snapshot && !found {
		effort, _ = recordedEffort(object(fields["info"]))
	}
	if !snapshot || found {
		s.settings.ReasoningEffort = effort
	}
}

func recordedEffort(fields map[string]json.RawMessage) (string, bool) {
	raw, ok := fields["effort"]
	if !ok {
		raw, ok = fields["reasoning_effort"]
	}
	if !ok {
		if _, ok = fields["reasoning"]; !ok {
			return "", false
		}
		raw = object(fields["reasoning"])["effort"]
	}
	// Preserve new level names without accepting arbitrary text in a tooltip.
	value, _ := asString(raw)
	value = strings.TrimSpace(value)
	if len(value) > 32 {
		return "", true
	}
	for i, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && (r >= '0' && r <= '9' || r == '_' || r == '-') {
			continue
		}
		return "", true
	}
	return value, true
}
