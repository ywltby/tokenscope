package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/settings"
)

type contractCase struct {
	name string
	fn   scenarioFunc
}

func contractCases(name string) []contractCase {
	switch name {
	case "ui-refresh":
		return []contractCase{{"settings-retry", settingsRetry},
			{"settings-stale-value", func(c *Case) error { return settingsLateRead(c, false) }},
			{"settings-stale-error", func(c *Case) error { return settingsLateRead(c, true) }},
			{"close-rollback", closePreferenceRollback}}
	case "ui-collection-status":
		return []contractCase{{"source-status-retry", sourceStatusRetry}, {"expired-query", expiredQueryRecovery}}
	case "ui-system":
		return []contractCase{{"token-colors", tokenColorRoundTrip}, {"popover-edges", popoverEdges}}
	case "ui-pricing":
		return []contractCase{{"content-states", usageContentStates}}
	}
	return nil
}

func runContractProbes(c *Case) error {
	for _, check := range contractCases(c.Name) {
		if err := c.Subcase(check.name, check.fn); err != nil {
			return fmt.Errorf("%s: %w", check.name, err)
		}
	}
	return nil
}

func panelControl(s *Session, label string, enabled bool) (Node, error) {
	return uiWaitNode(s, label, func(n Node) bool {
		return n.Label == label && slices.Contains(n.States, "disabled") != enabled && (!enabled || n.Supports("press"))
	})
}

func mark(c *Case, name string) error {
	return os.WriteFile(filepath.Join(c.Root, name), nil, 0600)
}
func releaseMarker(c *Case, name string) error {
	return retrySharing(c.Ctx, func() error { return os.Rename(filepath.Join(c.Root, name), filepath.Join(c.Root, name+"-released")) })
}

type contractEvent struct {
	Event string
	ID    string
}

func contractEvents(c *Case) ([]contractEvent, error) {
	raw, err := readFixtureFile(c.Ctx, filepath.Join(c.Root, "acceptance-trace.jsonl"))
	if err != nil {
		return nil, err
	}
	var events []contractEvent
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte{'\n'}) {
		var e contractEvent
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, nil
}
func awaitEvent(c *Case, event string, n int) error {
	return uiEventually(c.Ctx, 8*time.Second, "trace "+event, func() (bool, error) {
		events, e := contractEvents(c)
		if e != nil {
			return false, e
		}
		seen := 0
		for _, v := range events {
			if v.Event == event {
				seen++
			}
		}
		return seen >= n, nil
	})
}
func optIn(name string) map[string]string {
	return map[string]string{"TOKENSCOPE_ACCEPTANCE_TEST_CASE": name}
}

func waitForPersistedReportingZone(c *Case, zone string) error {
	const budget = 5 * time.Second
	ctx, cancel := context.WithTimeout(c.Ctx, budget)
	defer cancel()
	return uiEventually(ctx, budget, "time zone persisted while old read paused", func() (bool, error) {
		got, err := loadBusinessSettings(ctx, uiSettingsPath(c))
		return err == nil && got.Timezone != nil && *got.Timezone == zone, err
	})
}

func settingsRetry(c *Case) error {
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	if err := mark(c, "settings-read-fail"); err != nil {
		return err
	}
	s, err := c.Start(optIn("settings-probe"))
	if err != nil {
		return err
	}
	if err = uiSettingsSection(s, "General"); err != nil {
		return err
	}
	if _, err = s.Wait("Synthetic settings read failure"); err != nil {
		return err
	}
	if _, err = panelControl(s, "Close window", false); err != nil {
		return err
	}
	if err = releaseMarker(c, "settings-read-fail"); err != nil {
		return err
	}
	if err = s.Press("Retry"); err != nil {
		return err
	}
	if err = s.WaitGone("Synthetic settings read failure"); err != nil {
		return err
	}
	for _, label := range []string{"Close window", "Reporting time zone", "Language"} {
		if _, err = panelControl(s, label, true); err != nil {
			return err
		}
	}
	if err = s.Press("Data sources"); err != nil {
		return err
	}
	for _, label := range append(uiAppLabels[:], "Automatic read interval") {
		if _, err = panelControl(s, label, true); err != nil {
			return err
		}
	}
	if err = s.Capture("settings-retry-writable.png"); err != nil {
		return err
	}
	c.Prove("settings_failure_retry_restores_all_controls",
		fmt.Sprintf("Recoverable read error disabled dependent controls. Native Retry restored time zone, close action, language, all %d source switches and interval.", len(uiAppLabels)))
	return uiClose(s)
}
func settingsLateRead(c *Case, fail bool) error {
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	s, err := c.Start(optIn("settings-probe"))
	if err != nil {
		return err
	}
	if err = uiSettingsSection(s, "General"); err != nil {
		return err
	}
	if fail {
		if err = mark(c, "settings-read-fail"); err != nil {
			return err
		}
	}
	if err = mark(c, "settings-read-hold"); err != nil {
		return err
	}
	if err = s.Press("Summary"); err != nil {
		return err
	}
	if err = s.Press("Settings"); err != nil {
		return err
	}
	if err = awaitEvent(c, "settings_read_waiting", 1); err != nil {
		return err
	}
	if fail {
		if err = awaitEvent(c, "settings_read_rejected", 1); err != nil {
			return err
		}
	}
	if err = uiSelect(s, "Reporting time zone", "Asia/Tokyo"); err != nil {
		return err
	}
	if err = waitForPersistedReportingZone(c, "Asia/Tokyo"); err != nil {
		return err
	}
	if err = mark(c, "settings-read-hold-released"); err != nil {
		return err
	}
	if fail {
		if err = awaitEvent(c, "settings_read_finished_with_error", 1); err != nil {
			return err
		}
	}
	if !fail {
		if err = awaitEvent(c, "settings_read_completed", 2); err != nil {
			return err
		}
	}
	if fail {
		if err = releaseMarker(c, "settings-read-fail"); err != nil {
			return err
		}
	}
	if err = uiEventually(c.Ctx, 5*time.Second, "saved time zone remains active after old read", func() (bool, error) {
		nodes, e := s.Tree()
		if e != nil {
			return false, e
		}
		valid := false
		for _, n := range nodes {
			if n.Label == "Synthetic settings read failure" {
				return false, nil
			}
			if n.Label == "Reporting time zone" && n.Value == "Asia/Tokyo" && !slices.Contains(n.States, "disabled") {
				valid = true
			}
		}
		return valid, nil
	}); err != nil {
		return err
	}
	if fail {
		if _, err = panelControl(s, "Close window", true); err != nil {
			return err
		}
		c.Prove("late_failed_settings_read_does_not_downgrade_saved", "A failed native reload was held while a newer save committed. When released, the saved value, enabled close action, and absence of stale error were observed.")
	} else {
		c.Prove("saved_settings_survive_delayed_read", "A native reload captured UTC, then the time zone was changed and written during the hold. After the old read completed the control still showed Asia/Tokyo.")
	}
	return uiClose(s)
}
func closePreferenceRollback(c *Case) error {
	if err := uiSeed(c, func(p *settings.Settings) { p.CloseAction = nil }); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiSettingsSection(s, "General"); err != nil {
		return err
	}
	before, err := os.ReadFile(uiSettingsPath(c))
	if err != nil {
		return err
	}
	unlock, err := uiHoldSettingsForRead(uiSettingsPath(c))
	if err != nil {
		return err
	}
	control, err := uiWaitNode(s, "close-action popup", func(n Node) bool {
		return n.Label == "Close window" && n.Role == "popUpButton"
	})
	if err != nil {
		unlock()
		return err
	}
	x, y := control.Bounds.Center()
	if err = s.Click(x, y); err != nil {
		unlock()
		return err
	}
	// This action is expected to roll back; do not wait for Exit to
	// become the selected value as the successful-select helper would.
	if err = s.Press("Exit"); err != nil {
		unlock()
		return err
	}
	if _, err = uiWaitNode(s, "close write roll back", func(n Node) bool { return n.Role == "alert" && strings.Contains(n.Label, "原子替换") }); err != nil {
		unlock()
		return err
	}
	after, err := os.ReadFile(uiSettingsPath(c))
	unlock()
	if err != nil {
		return err
	}
	if !bytes.Equal(before, after) {
		return fmt.Errorf("rejected remembered action changed settings")
	}
	if err = s.Close(); err != nil {
		return err
	}
	if _, err = s.Wait("Remember this choice"); err != nil {
		return err
	}
	if err = s.Press("Exit"); err != nil {
		return err
	}
	if err = s.Exit(); err != nil {
		return err
	}
	c.Prove("close_action_write_failure_rolls_back_to_confirmed", "Locked the isolated settings file, confirmed a real atomic replacement failure and byte identity, then closed the real window. It still asked rather than using the rejected Exit preference.")
	return nil
}

func sourceStatusRetry(c *Case) error {
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	if err := uiClaudeEvent(uiDefaultClaude(c), "source-probe", "usage", time.Now().Add(-time.Minute)); err != nil {
		return err
	}
	if err := mark(c, "source-status-fail"); err != nil {
		return err
	}
	s, err := c.Start(optIn("source-status-error"))
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 12*time.Second); err != nil {
		return err
	}
	if err = uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if _, err = uiWaitNode(s, "source error message", func(n Node) bool { return strings.Contains(n.Label, "Synthetic source status failure") }); err != nil {
		return err
	}
	if err = releaseMarker(c, "source-status-fail"); err != nil {
		return err
	}
	if err = s.Press("Retry"); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 8*time.Second, "source error leaves native tree", func() (bool, error) {
		nodes, e := s.Tree()
		if e != nil {
			return false, e
		}
		for _, n := range nodes {
			if strings.Contains(n.Label, "Synthetic source status failure") {
				return false, nil
			}
		}
		return true, nil
	}); err != nil {
		return err
	}
	if err = s.Press("Summary"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 8*time.Second); err != nil {
		return err
	}
	c.Prove("source_status_failure_recovers_without_losing_summary", "Native source-status read failed independently, then succeeded on its own Retry. The main Requests value remained 1.")
	return uiClose(s)
}
func expiredQueryRecovery(c *Case) error {
	if err := uiSeed(c, func(p *settings.Settings) { p.UI.ViewFilters = &settings.ViewFilters{By: "model"} }); err != nil {
		return err
	}
	if err := uiClaudeModelEvent(uiDefaultClaude(c), "expired", "usage", "native-expiring-model", 61, time.Now().Add(-time.Minute)); err != nil {
		return err
	}
	s, err := c.Start(optIn("expired-query"))
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 12*time.Second); err != nil {
		return err
	}
	if err = s.Press("By model"); err != nil {
		return err
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	var row Node
	for _, n := range nodes {
		if n.Role == "row" && n.Label == "native-expiring-model" && n.Supports("press") {
			row = n
			break
		}
	}
	if row.ID == "" {
		return fmt.Errorf("model row absent from native tree")
	}
	if err = s.Client.Act(c.Ctx, s.Window, row.ID, "scrollIntoView", nil); err != nil {
		return err
	}
	row, err = uiWaitNode(s, "visible drillable model", func(n Node) bool { return n.Role == "row" && n.Label == "native-expiring-model" && n.Supports("press") })
	if err != nil {
		return err
	}
	if err = s.Client.Act(c.Ctx, s.Window, row.ID, "press", nil); err != nil {
		return err
	}
	if err = awaitEvent(c, "query_expired", 2); err != nil {
		return err
	}
	if _, err = s.Wait("Clear drilldown"); err != nil {
		return err
	}
	if err = s.Scroll(400, 200, 0, -1800); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 8*time.Second); err != nil {
		return err
	}
	if err = s.Scroll(40, 200, 0, 2400); err != nil {
		return err
	}
	retry, err := uiWaitNode(s, "retry in request details", func(n Node) bool {
		return n.Label == "Retry" && n.Supports("press")
	})
	if err != nil {
		return err
	}
	if err = s.Client.Act(c.Ctx, s.Window, retry.ID, "press", nil); err != nil {
		return err
	}
	if err = awaitEvent(c, "query_began", 3); err != nil {
		return err
	}
	events, err := contractEvents(c)
	if err != nil {
		return err
	}
	var began, expired []string
	for _, e := range events {
		switch e.Event {
		case "query_began":
			began = append(began, e.ID)
		case "query_expired":
			expired = append(expired, e.ID)
		}
	}
	if len(began) != 3 || !slices.Equal(expired, began[:2]) || slices.Contains(began, "") ||
		began[0] == began[1] || slices.Contains(expired, began[2]) {
		return fmt.Errorf("expected initial query, one automatic recovery and one native retry, began=%q expired=%q", began, expired)
	}
	if _, err = uiWaitNode(s, "recovered request table", func(n Node) bool {
		return n.Role == "table" && n.Label == "Request details"
	}); err != nil {
		return err
	}
	if _, err = s.Wait("Clear drilldown"); err != nil {
		return err
	}
	c.Record("query_recovery_trace", events)
	c.Prove("expired_query_recovers_as_one_new_batch", "The model drill reused the initial query. Expiry rebuilt it once. On repeated expiry, native Retry opened one distinct query and restored the request table.")
	return uiClose(s)
}

func tokenColorRoundTrip(c *Case) error {
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiSettingsSection(s, "Appearance"); err != nil {
		return err
	}
	if err = s.Press("Input"); err != nil {
		return err
	}
	hex, err := s.Wait("Hex")
	if err != nil {
		return err
	}
	x, y := hex.Bounds.Center()
	if err = s.Click(x, y); err != nil {
		return err
	}
	if err = s.Key("Ctrl+A"); err != nil {
		return err
	}
	if err = s.Client.Input(c.Ctx, s.Window, InputEvent{Type: "text", Text: "#123456"}); err != nil {
		return err
	}
	if err = s.Key("Tab"); err != nil {
		return err
	}
	check := func(expect bool) error {
		return uiEventually(c.Ctx, 7*time.Second, "persisted color override", func() (bool, error) {
			p, e := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
			if e != nil || p.UI == nil {
				return false, e
			}
			if expect {
				for _, v := range p.UI.TokenColors {
					if strings.EqualFold(v, "#123456") {
						return true, nil
					}
				}
				return false, nil
			}
			return len(p.UI.TokenColors) == 0, nil
		})
	}
	if err = check(true); err != nil {
		return err
	}
	if err = s.Key("Escape"); err != nil {
		return err
	}
	if err = uiClose(s); err != nil {
		return err
	}
	s, err = c.Start()
	if err != nil {
		return err
	}
	if err = uiSettingsSection(s, "Appearance"); err != nil {
		return err
	}
	if _, err = uiWaitNode(s, "ColorWell restored", func(n Node) bool {
		return n.Role == "colorWell" && n.Label == "Input" && (strings.EqualFold(n.Value, "#123456") || strings.EqualFold(n.Description, "#123456"))
	}); err != nil {
		return err
	}
	if err = s.Press("Reset colors"); err != nil {
		return err
	}
	if err = check(false); err != nil {
		return err
	}
	c.Prove("token_colors_customize_persist_and_reset", "Typed an exact hex value into the native ColorWell, observed its persisted value after a real restart, then used Reset colors and verified the overrides disappeared.")
	return uiClose(s)
}

func usageContentStates(c *Case) error {
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 8*time.Second, "completed empty scope with no quoted cost", func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		requests, ok := uiMetric(nodes, "Requests")
		_, empty := uiFind(nodes, func(n Node) bool { return n.Label == "No usage in this range" })
		_, quoted := uiMetric(nodes, "Estimated cost")
		_, chart := uiNamedRole(nodes, "Aggregation", "table")
		return empty && ok && requests.Label == "—" && !quoted && !chart, nil
	}); err != nil {
		return err
	}
	if err = s.Capture("empty.png"); err != nil {
		return err
	}
	if err = uiClaudeModelEvent(uiDefaultClaude(c), "state", "unknown", "native-unpriced", 25, time.Now().Add(-time.Minute)); err != nil {
		return err
	}
	if err = s.Press("Refresh"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 8*time.Second); err != nil {
		return err
	}
	if _, err = s.Wait("Unknown"); err != nil {
		return err
	}
	if err = s.Capture("unknown.png"); err != nil {
		return err
	}
	if err = uiClaudeModelEvent(uiDefaultClaude(c), "state", "priced", "native-priced", 50, time.Now().Add(-time.Minute)); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(c.Data, "pricing.toml"), []byte("[[model]]\nprefix = \"native-priced\"\ninput = 1000\noutput = 1000\ncache_write = 1000\ncache_read = 1000\n"), 0600); err != nil {
		return err
	}
	if err = s.Press("Refresh"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 2, 8*time.Second); err != nil {
		return err
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	// The priced event contains 50 input, 17 output, 19 cache-write and 23 cache-read tokens.
	const partialCost = "$0.1090"
	if !slices.ContainsFunc(nodes, func(n Node) bool { return n.Label == partialCost && n.Supports("press") }) {
		return fmt.Errorf("partial price total is not the expected native amount")
	}
	if err = s.Press(partialCost); err != nil {
		return err
	}
	if _, err = uiWaitNode(s, "partial price info", func(n Node) bool {
		return strings.Contains(strings.ToLower(n.Label), "unpricing") || strings.Contains(strings.ToLower(n.Label), "unpriced")
	}); err != nil {
		return err
	}
	if err = s.Capture("partial.png"); err != nil {
		return err
	}
	c.Prove("empty_unknown_partial_have_correct_content", "The completed empty scope showed a dash and no cost button or data table. Unpriced requests showed Unknown. Partial pricing exposed both the subtotal and the remaining unpriced tokens.")
	return uiClose(s)
}
