package qoder

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

const ParseRevision = "qoder-state-v5"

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

	details := s.Transcript.usage(counts, s.Usage.Latest)
	rawModel, modelMissing := sessionModel(s.Usage.Credits, details)
	return model.UsageEvent{
		TS:                ts,
		Agent:             agent,
		Model:             rawModel,
		ModelMissing:      modelMissing,
		ObservedRequests:  int64(len(s.Transcript.Rows)),
		SessionUsage:      details,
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

// Preserve case and punctuation. Only the renderer adds line breaks.
func modelLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.ContainsAny(raw, "<>") || strings.ContainsFunc(raw, unicode.IsControl) {
		return ""
	}
	return raw
}

func isInternalCode(raw string) bool {
	lower := strings.ToLower(raw)
	base, _, _ := strings.Cut(lower, "_")
	switch base {
	case "qmodel", "dfmodel", "gfmodel", "qfmodel", "hmodel", "dmodel", "gmodel", "kmodel", "mmodel", "xmodel", "jmodel", "q37fmodel", "gm51model", "smodel", "cmodel":
		return true
	}
	return strings.HasPrefix(lower, "qoder_") || strings.HasPrefix(lower, "qoder-")
}

func isRoute(label string) bool {
	switch strings.ToLower(label) {
	case "auto", "fast", "ultimate", "performance", "efficient", "unknown", "none", "default", "null":
		return true
	}
	return isInternalCode(label)
}

func sessionModel(credits json.RawMessage, details *model.SessionUsage) (string, bool) {
	// Assistant IDs take precedence over billing-side routing keys.
	var ids []string
	if details != nil {
		for _, part := range details.Models {
			if part.Model != "" {
				ids = append(ids, part.Model)
			}
		}
		if len(ids) > 0 {
			return strings.Join(ids, "\n"), len(details.Models) > 1 || isRoute(ids[0])
		}
	}
	var payload struct {
		ByModel map[string]json.RawMessage `json:"byModel"`
	}
	if json.Unmarshal(credits, &payload) == nil {
		for raw := range payload.ByModel {
			if id := modelLabel(raw); id != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return model.UnknownModel, true
	}
	slices.Sort(ids)
	return strings.Join(ids, "\n"), len(ids) > 1 || isRoute(ids[0])
}
