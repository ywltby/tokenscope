package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/settings"
)

const uiPoll = 75 * time.Millisecond

func uiScenarios() map[string]scenarioFunc {
	return map[string]scenarioFunc{
		"ui-refresh":           uiRefresh,
		"ui-system":            uiSystem,
		"ui-collection-status": uiCollectionStatus,
		"ui-source-paths":      uiSourcePaths,
		"ui-antigravity-ide":   uiAntigravityIDE,
	}
}

func uiPtr[T any](v T) *T { return &v }

func uiSettingsPath(c *Case) string { return filepath.Join(c.Data, "settings.toml") }

func uiSeed(c *Case, change func(*settings.Settings)) error {
	for _, root := range [][]string{
		{"claude", "projects"}, {"codex", "sessions"}, {"codex", "archived_sessions"},
		{"workbuddy", "projects"}, {"workbuddy-ai", "projects"}, {"antigravity-cli"}, {"codebuddy-cli", "projects"},
		{"qoder", "projects"}, {"qoder-cn", "projects"}, {"opencode"},
	} {
		if err := os.MkdirAll(filepath.Join(append([]string{c.Root, "sources"}, root...)...), 0700); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(c.Data, 0700); err != nil {
		return err
	}
	return settings.Update(uiSettingsPath(c), func(s *settings.Settings) error {
		s.PrivacyPolicyAccepted, s.UserAgreementAccepted = true, true
		s.PrivacyPolicyRevision, s.UserAgreementRevision = uiPtr(settings.PrivacyPolicyRevision), uiPtr(settings.PrivacyPolicyRevision)
		s.Language, s.Timezone, s.CloseAction = uiPtr("en"), uiPtr("UTC"), uiPtr("quit")
		s.PriceAutoSync = false
		s.CollectIntervalSecs = uiPtr(uint32(30))
		s.UI = &settings.UISettings{LegacyUIPrefsMigrated: true}
		if change != nil {
			change(s)
		}
		return nil
	})
}

func uiDefaultClaude(c *Case) string {
	return filepath.Join(c.Root, "sources", "claude", "projects")
}

func uiClaudeEvent(root, bucket, event string, at time.Time) error {
	return uiClaudeModelEvent(root, bucket, event, "claude-sonnet-4-5-20250929", 310, at)
}

func uiClaudeModelEvent(root, bucket, event, model string, input int, at time.Time) error {
	return uiClaudeUsageEvent(root, bucket, event, model, at,
		map[string]int{"input_tokens": input, "output_tokens": 17, "cache_creation_input_tokens": 19, "cache_read_input_tokens": 23})
}

func uiClaudeUsageEvent(root, bucket, event, model string, at time.Time, usage map[string]int) error {
	path := filepath.Join(root, bucket, "usage.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	data := map[string]any{
		"type": "assistant", "timestamp": at.UTC().Format(time.RFC3339Nano),
		"sessionId": "ui-fixture-" + bucket, "cwd": "C:/acceptance/ui-fixture/" + bucket,
		"message": map[string]any{
			"id": "ui-event-" + event, "model": model,
			"usage": usage,
		},
	}
	err = json.NewEncoder(f).Encode(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func uiEventually(ctx context.Context, within time.Duration, reason string, f func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	tick := time.NewTicker(uiPoll)
	defer tick.Stop()
	for {
		ok, err := f()
		if err != nil {
			return fmt.Errorf("%s: %w", reason, err)
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", reason, ctx.Err())
		case <-tick.C:
		}
	}
}

func uiVisible(n Node) bool {
	return n.Bounds.Width > 0 && n.Bounds.Height > 0 && !slices.Contains(n.States, "offscreen")
}

func uiFind(nodes []Node, match func(Node) bool) (Node, bool) {
	for _, n := range nodes {
		if uiVisible(n) && match(n) {
			return n, true
		}
	}
	return Node{}, false
}

func uiNamedRole(nodes []Node, label, role string) (Node, bool) {
	return uiFind(nodes, func(n Node) bool { return n.Label == label && n.Role == role })
}

func uiWaitNode(s *Session, description string, match func(Node) bool) (Node, error) {
	var result Node
	err := uiEventually(s.Case.Ctx, 8*time.Second, "find "+description, func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		var ok bool
		result, ok = uiFind(nodes, match)
		return ok, nil
	})
	return result, err
}

func uiMetric(nodes []Node, caption string) (Node, bool) {
	// Unlabeled layout columns are flattened by MyGo's access tree.
	// The aligned left edge distinguishes values in neighboring hero
	// columns even when they all share the same accessible parent.
	var label Node
	for _, n := range nodes {
		if n.Label == caption && uiVisible(n) && (label.Bounds.Height == 0 || n.Bounds.Y < label.Bounds.Y) {
			label = n
		}
	}
	if label.Bounds.Height == 0 {
		return Node{}, false
	}
	var value Node
	score := math.Inf(1)
	for _, n := range nodes {
		dx, dy := math.Abs(n.Bounds.X-label.Bounds.X), n.Bounds.Y-label.Bounds.Y
		if !uiVisible(n) || n.Label == "" || n.Label == caption || dx > 6 || dy <= 0 || dy > 45 {
			continue
		}
		if caption == "Estimated cost" && n.Role != "button" {
			continue
		}
		if candidate := dx*4 + dy; candidate < score {
			score, value = candidate, n
		}
	}
	return value, !math.IsInf(score, 1)
}

func uiRequestMetric(nodes []Node) (int, bool) {
	n, ok := uiMetric(nodes, "Requests")
	if !ok {
		return 0, false
	}
	value, err := strconv.Atoi(strings.ReplaceAll(n.Label, ",", ""))
	return value, err == nil
}

func uiWaitRequests(s *Session, expected int, within time.Duration) error {
	last := -1
	err := uiEventually(s.Case.Ctx, within, fmt.Sprintf("visible Requests value %d", expected), func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		if count, ok := uiRequestMetric(nodes); ok {
			last = count
		}
		return last == expected, nil
	})
	if err != nil {
		return fmt.Errorf("%w (last observed %d)", err, last)
	}
	return nil
}

func uiWindow(s *Session) (Window, error) {
	windows, err := s.Client.Windows(s.Case.Ctx)
	if err != nil {
		return Window{}, err
	}
	for _, w := range windows {
		if w.ID == s.Window && w.ContentBounds.Width > 0 && w.ContentBounds.Height > 0 {
			return w, nil
		}
	}
	return Window{}, fmt.Errorf("owned native window %d has no content bounds", s.Window)
}

func uiSettingsSection(s *Session, section string) error {
	if err := s.Press("Settings"); err != nil {
		return err
	}
	return s.Press(section)
}

func uiSendChoice(s *Session, label, option string) (Node, error) {
	n, err := uiWaitNode(s, "native select "+label, func(n Node) bool {
		return n.Label == label && (n.Role == "comboBox" || n.Role == "popUpButton" || n.Role == "menuButton" || n.Supports("press")) &&
			!slices.Contains(n.States, "disabled")
	})
	if err != nil {
		return n, err
	}
	x, y := n.Bounds.Center()
	if err := s.Click(x, y); err != nil {
		return n, err
	}
	return n, s.Press(option)
}

// uiChoose sends a selection without requiring it to stick. This lets fault
// scenarios witness the actual error or rollback.
func uiChoose(s *Session, label, option string) error {
	_, err := uiSendChoice(s, label, option)
	return err
}

func uiSelect(s *Session, label, option string) error {
	before, err := businessTrace(s.Case)
	if err != nil {
		return err
	}
	n, err := uiSendChoice(s, label, option)
	if err != nil {
		return err
	}
	return uiEventually(s.Case.Ctx, 8*time.Second, label+" saved "+option, func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		return uiSelectionSaved(s.Case, len(before), n, option, nodes)
	})
}

func uiSelectionSaved(c *Case, after int, control Node, option string, nodes []Node) (bool, error) {
	// Language changes can translate the exposed label on the very frame
	// that commits the selection. Match the same semantic element ID then.
	_, selected := uiFind(nodes, func(n Node) bool {
		return (n.ID == control.ID || n.Label == control.Label) && n.Value == option
	})
	if !selected || control.Value == option {
		return selected, nil
	}
	return settingsUpdatedSince(c, after)
}

// Settings controls display optimistic values. On Windows, opening
// settings.toml before MoveFileEx finishes can make the save fail.
// Check the receipt first, then let the scenario verify the actual file.
func settingsUpdatedSince(c *Case, after int) (bool, error) {
	rows, err := businessTrace(c)
	if err != nil {
		return false, err
	}
	path := uiSettingsPath(c)
	return slices.ContainsFunc(rows, func(row businessTraceEntry) bool {
		return row.Seq > uint64(after) && row.Event == "settings_write" && row.Origin == "settings_update" &&
			strings.EqualFold(row.Path, path)
	}), nil
}

func uiClose(s *Session) error {
	if err := s.Close(); err != nil {
		return err
	}
	return s.Exit()
}

func uiVisibleStatus(nodes []Node) (Node, bool) {
	return uiFind(nodes, func(n Node) bool {
		return n.Role == "status" && strings.Contains(n.Description, "Reads every")
	})
}
