package qoder

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

const ParseRevision = "qoder-state-v1"

// AgentKind returns the core model identifier corresponding to App.
func (a App) AgentKind() (model.AgentKind, error) {
	switch a {
	case AppQoder:
		return model.Qoder, nil
	case AppQoderCN:
		return model.QoderCN, nil
	default:
		return "", ErrUnsupportedApp
	}
}

// AppFromAgent resolves the Qoder product family for a core model agent.
func AppFromAgent(agent model.AgentKind) (App, error) {
	switch agent {
	case model.Qoder:
		return AppQoder, nil
	case model.QoderCN:
		return AppQoderCN, nil
	default:
		return "", ErrUnsupportedApp
	}
}

// SessionTimestamp picks the event timestamp for a decrypted Qoder session.
// Usage.UpdatedAt leads so active resumed sessions land in recent windows.
func SessionTimestamp(s Session) (time.Time, bool) {
	for _, candidate := range []time.Time{s.Usage.UpdatedAt, s.UpdatedAt, s.CreatedAt} {
		if !candidate.IsZero() {
			return candidate.UTC(), true
		}
	}
	return time.Time{}, false
}

// ParseSession converts a decrypted Qoder state.json ledger into one cumulative UsageEvent.
// Zero-total sessions return ok=false, err=nil so callers skip them cleanly.
func ParseSession(s Session) (model.UsageEvent, bool, error) {
	agent, err := s.App.AgentKind()
	if err != nil {
		return model.UsageEvent{}, false, err
	}
	sessionID := strings.TrimSpace(s.SessionID)
	segmentKey := strings.TrimSpace(s.SegmentKey)
	if sessionID == "" || segmentKey == "" {
		return model.UsageEvent{}, false, ErrMalformedState
	}
	ts, ok := SessionTimestamp(s)
	if !ok {
		return model.UsageEvent{}, false, fmt.Errorf("%w: 缺少时间戳", ErrMalformedState)
	}
	counts, err := s.Usage.Total.NormalizedBuckets()
	if err != nil {
		return model.UsageEvent{}, false, err
	}
	if counts.Input == 0 && counts.Output == 0 && counts.CacheWrite == 0 && counts.CacheRead == 0 {
		return model.UsageEvent{}, false, nil
	}

	project := model.UnknownProject
	var initialCWD, eventCWD *string
	if strings.TrimSpace(s.ProjectRoot) != "" {
		if norm, normOK := projectpath.Normalize(s.ProjectRoot); normOK {
			project = norm
			cwd := norm
			initialCWD = &cwd
			eventCWD = &cwd
		}
	}

	rawModel, modelMissing := resolveUsageModel(s.Usage.Credits)
	return model.UsageEvent{
		TS:                ts,
		Agent:             agent,
		Model:             rawModel,
		ModelMissing:      modelMissing,
		SessionID:         sessionID,
		RecordID:          segmentKey,
		Project:           project,
		SessionInitialCWD: initialCWD,
		EventCWD:          eventCWD,
		SourcePath:        s.StatePath,
		InputTokens:       counts.Input,
		OutputTokens:      counts.Output,
		CacheWriteTokens:  counts.CacheWrite,
		CacheReadTokens:   counts.CacheRead,
		QoderRevision:     max(0, s.Revision),
	}, true, nil
}

func resolveUsageModel(credits json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(credits))
	if trimmed == "" || trimmed == "null" {
		return model.UnknownModel, true
	}
	var payload struct {
		ByModel map[string]json.RawMessage `json:"byModel"`
	}
	if json.Unmarshal(credits, &payload) != nil || len(payload.ByModel) == 0 {
		return model.UnknownModel, true
	}
	var models []string
	seen := make(map[string]bool, len(payload.ByModel))
	for raw := range payload.ByModel {
		candidate := strings.TrimSpace(raw)
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		models = append(models, candidate)
	}
	if len(models) != 1 {
		return model.UnknownModel, true
	}
	single := models[0]
	if isInternalOrMissingModel(single) {
		return model.UnknownModel, true
	}
	return single, false
}

func isInternalOrMissingModel(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "<>") || strings.ContainsFunc(raw, unicode.IsControl) {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch lower {
	case "", "unknown", "none", "default", "auto", "qfmodel", "dfmodel", "gfmodel", "hmodel":
		return true
	}
	return strings.HasPrefix(lower, "qmodel_") || strings.HasPrefix(lower, "qoder_") || strings.HasPrefix(lower, "qoder-")
}
