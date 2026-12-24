package report

import (
	"context"
	"fmt"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// preflightAntigravityIDESessions rejects complete legacy IDE sessions whose
// response facts or group evidence disagree with this round or saved history.
// No session is ever partially published.
func preflightAntigravityIDESessions(ctx context.Context, db *history.DB, events []model.UsageEvent,
	registrations []history.SourceFileRecord, warn func(model.AgentKind, string)) ([]model.UsageEvent, []history.SourceFileRecord, bool, error) {
	byPath := make(map[string][]model.UsageEvent)
	for _, event := range events {
		if event.Agent == model.AntigravityIDE {
			byPath[event.SourcePath] = append(byPath[event.SourcePath], event)
		}
	}
	candidates := make([]history.AntigravityIDECandidate, 0, len(registrations))
	for i := range registrations {
		record := &registrations[i]
		if record.Key.App != model.AntigravityIDE {
			continue
		}
		candidates = append(candidates, history.AntigravityIDECandidate{
			File: record.Key, Groups: record.AntigravityIDEGroups, Events: byPath[record.Key.Path],
		})
	}
	if len(candidates) == 0 {
		return events, registrations, false, nil
	}
	conflicts, err := db.CheckAntigravityIDECandidates(ctx, candidates)
	if err != nil {
		return nil, nil, false, err
	}
	if len(conflicts) == 0 {
		return events, registrations, false, nil
	}
	conflictPaths := make(map[string]bool)
	for key := range conflicts {
		conflictPaths[key.Path] = true
		warn(model.AntigravityIDE, fmt.Sprintf("%s 会话响应或分组证据冲突，本轮不采入：%s", sourceDisplayName(model.AntigravityIDE), key.Path))
	}
	keptEvents := events[:0]
	for _, event := range events {
		if event.Agent == model.AntigravityIDE && conflictPaths[event.SourcePath] {
			continue
		}
		keptEvents = append(keptEvents, event)
	}
	keptRegistrations := registrations[:0]
	for _, record := range registrations {
		if record.Key.App == model.AntigravityIDE && conflicts[record.Key] {
			continue
		}
		keptRegistrations = append(keptRegistrations, record)
	}
	return keptEvents, keptRegistrations, true, nil
}
