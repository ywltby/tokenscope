package e2e

import (
	"bytes"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

func uiSourcePaths(c *Case) error {
	manual := filepath.Join(c.Root, "fixtures", "legacy-claude")
	if err := uiSeed(c, func(p *settings.Settings) {
		p.Sources.Claude = &settings.SourceConfig{Enabled: true, AutoDiscover: false,
			ExcludedAutoPaths: []string{uiDefaultClaude(c)},
			AdditionalPaths:   []settings.AdditionalSourcePath{{Path: manual, Enabled: true}},
		}
		p.Sources.WorkBuddyAI = &settings.SourceConfig{Enabled: false, AutoDiscover: true}
	}); err != nil {
		return err
	}
	if err := uiClaudeEvent(manual, "legacy", "retained", time.Now().Add(-2*time.Minute)); err != nil {
		return err
	}
	if err := writeCodeBuddySteps(c.Root, "before-disable"); err != nil {
		return err
	}
	if err := seedPrivacyZCode(c); err != nil {
		return err
	}
	const seededRequests = 5 // One Claude request, two CodeBuddy steps and two ZCode requests.
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, seededRequests, 12*time.Second); err != nil {
		return err
	}
	if err = uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if err = uiSourcesLayoutOnScreen(s, true); err != nil {
		return err
	}
	if err = uiAntigravityDefaultSource(s, "before_restart"); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "ZCode", false); err != nil {
		return err
	}
	if err = uiSourceIntervalChoices(s); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "CodeBuddy CLI", false); err != nil {
		return err
	}
	if _, err = uiWaitNode(s, "custom reset action scoped to Claude Code", func(n Node) bool {
		return n.Label == "Reset to default" && strings.Contains(n.Description, "Claude Code") && n.Supports("press")
	}); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "Claude Code", false); err != nil {
		return err
	}
	var disabled settings.Settings
	path := uiSettingsPath(c)
	if err = uiEventually(c.Ctx, 7*time.Second, "Claude disabled before reset", func() (bool, error) {
		prefs, err := loadBusinessSettings(c.Ctx, path)
		disabled = prefs
		return prefs.Sources.Claude != nil && !prefs.Sources.Claude.Enabled &&
			prefs.Sources.CodeBuddyCLI != nil && !prefs.Sources.CodeBuddyCLI.Enabled &&
			prefs.Sources.ZCode != nil && !prefs.Sources.ZCode.Enabled, err
	}); err != nil {
		return err
	}
	originalFile, err := fsutil.InspectNoFollow(path)
	if err != nil {
		return err
	}
	original, err := readFixtureFile(c.Ctx, path)
	if err != nil {
		return err
	}
	if err = s.Press("Reset to default"); err != nil {
		return err
	}
	if _, err = s.Wait("Restore default discovery for Claude Code?"); err != nil {
		return err
	}
	if err = s.Capture("source-reset-confirmation.png"); err != nil {
		return err
	}
	if err = s.Press("Cancel"); err != nil {
		return err
	}
	if err = s.WaitGone("Confirm reset"); err != nil {
		return err
	}
	canceled, err := readFixtureFile(c.Ctx, path)
	if err != nil {
		return err
	}
	canceledFile, err := fsutil.InspectNoFollow(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(original, canceled) || originalFile.FileIndex != canceledFile.FileIndex ||
		!originalFile.Modified.Equal(canceledFile.Modified) {
		return fmt.Errorf("cancel rewrote isolated settings.toml")
	}
	if err = s.Press("Reset to default"); err != nil {
		return err
	}
	if err = s.Press("Confirm reset"); err != nil {
		return err
	}
	var prefs settings.Settings
	// The confirmation dialog temporarily removes the background widgets
	// from the native tree. A missing button alone does not prove the
	// asynchronous reset has reached disk.
	if err = uiEventually(c.Ctx, 8*time.Second, "source reset restored discovery and kept Claude disabled on disk", func() (bool, error) {
		var loadErr error
		prefs, loadErr = loadBusinessSettings(c.Ctx, path)
		return uiResetSettled(prefs.Sources.Claude), loadErr
	}); err != nil {
		return fmt.Errorf("%w (last observed %+v)", err, prefs.Sources.Claude)
	}
	if err = s.WaitGone("Reset to default"); err != nil {
		return err
	}
	prefs.Sources.Claude, disabled.Sources.Claude = nil, nil
	if !reflect.DeepEqual(prefs, disabled) {
		return fmt.Errorf("reset changed settings outside target Claude discovery configuration")
	}
	if err = uiSourcesLayoutOnScreen(s, false); err != nil {
		return err
	}
	if err = uiSourceRejected(s); err != nil {
		return err
	}
	if err = s.Press("Summary"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, seededRequests, 8*time.Second); err != nil {
		return err
	}
	if err = uiClose(s); err != nil {
		return err
	}
	if err = uiClaudeEvent(uiDefaultClaude(c), "defaults", "discovered-after-reset", time.Now().Add(-time.Second)); err != nil {
		return err
	}
	if err = writeCodeBuddySteps(c.Root, "while-disabled"); err != nil {
		return err
	}
	s, err = c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, seededRequests, 10*time.Second); err != nil {
		return err
	}
	if err = uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if err = uiSourcesLayoutOnScreen(s, false); err != nil {
		return err
	}
	if err = uiAntigravityDefaultSource(s, "after_restart"); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "ZCode", true); err != nil {
		return fmt.Errorf("ZCode switch did not retain the disabled setting across restart: %w", err)
	}
	if err = uiSourceToggle(s, "Claude Code", true); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "CodeBuddy CLI", true); err != nil {
		return err
	}
	if err = s.Press("Usage data"); err != nil {
		return err
	}
	if err = s.Press("Technical details"); err != nil {
		return err
	}
	wantDB := filepath.ToSlash(privacyZCodePath(c))
	if _, err = uiWaitNode(s, "effective ZCode database file", func(n Node) bool {
		return strings.EqualFold(filepath.ToSlash(n.Label), wantDB)
	}); err != nil {
		return err
	}
	expected := filepath.ToSlash(uiDefaultClaude(c))
	if _, err = uiWaitNode(s, "effective default Claude projects directory", func(n Node) bool {
		return strings.EqualFold(filepath.ToSlash(n.Label), expected)
	}); err != nil {
		return err
	}
	codeBuddyRoot := filepath.Join(c.Root, "sources", "codebuddy-cli", "projects")
	if _, err = uiWaitNode(s, "isolated CodeBuddy projects directory", func(n Node) bool {
		return strings.EqualFold(filepath.ToSlash(n.Label), filepath.ToSlash(codeBuddyRoot))
	}); err != nil {
		return err
	}
	if err = s.Press("Summary"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, seededRequests+3, 14*time.Second); err != nil {
		return err
	}
	if err = businessAppFilter(s, "CodeBuddy CLI"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 4, 8*time.Second); err != nil {
		return err
	}
	c.check("codebuddy_cli_disabled_retains_history", true, "The disabled source kept its two steps across restart and collected two new steps only after re-enabling.")
	c.Record("source_cancel_settings_byte_count", len(canceled))
	c.Record("source_cancel_file_identity_before_and_after", []uint64{originalFile.FileIndex, canceledFile.FileIndex})
	c.Record("restored_effective_projects_path", expected)
	c.Prove("source_paths_management_contract", "原生读取间隔置顶，七个应用各一个总开关。取消不写入设置，确认只恢复 Claude 发现规则。重启后保留旧请求和开关状态，重新启用 CodeBuddy CLI 后采集新增步骤。技术详情显示两个新来源的生效路径。")
	return uiClose(s)
}

func uiAntigravityDefaultSource(s *Session, phase string) error {
	switchNode, err := uiWaitNode(s, "enabled Antigravity default source switch", func(n Node) bool {
		return n.Label == "Antigravity CLI" && n.Role == "switch" && n.Supports("press") &&
			slices.Contains(n.States, "checked") && !slices.Contains(n.States, "disabled")
	})
	if err != nil {
		return err
	}
	if err = s.Press("Usage data"); err != nil {
		return err
	}
	if err = s.Press("Technical details"); err != nil {
		return err
	}
	expected := filepath.Join(s.Case.Root, "sources", "antigravity-cli")
	var detailNodes []Node
	if err = uiEventually(s.Case.Ctx, 8*time.Second, "enabled Antigravity default source inside the case root", func() (bool, error) {
		var treeErr error
		detailNodes, treeErr = s.Tree()
		if treeErr != nil {
			return false, treeErr
		}
		return uiValidateAntigravityDefault(switchNode, detailNodes, expected) == nil, nil
	}); err != nil {
		return fmt.Errorf("%s: %w: %v", phase, err, uiValidateAntigravityDefault(switchNode, detailNodes, expected))
	}
	s.Case.Record("antigravity_default_source_"+phase, expected)
	s.Case.check("antigravity_default_source_"+phase, true, "enabled switch and effective directory verified in native settings")
	if err = s.Press("Technical details"); err != nil {
		return err
	}
	return s.Press("Data sources")
}

func uiValidateAntigravityDefault(toggle Node, details []Node, expected string) error {
	if toggle.Label != "Antigravity CLI" || toggle.Role != "switch" ||
		!slices.Contains(toggle.States, "checked") || slices.Contains(toggle.States, "disabled") {
		return fmt.Errorf("Antigravity default source is not enabled: %+v", toggle)
	}
	for _, n := range details {
		if strings.EqualFold(filepath.ToSlash(n.Label), filepath.ToSlash(expected)) {
			return nil
		}
	}
	return fmt.Errorf("Antigravity effective directory is missing: %s", expected)
}

func uiSourcesLayoutOnScreen(s *Session, custom bool) error {
	var assertion error
	err := uiEventually(s.Case.Ctx, 8*time.Second, "six compact data source controls", func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		var visible []Node
		for _, n := range nodes {
			if uiVisible(n) {
				visible = append(visible, n)
			}
		}
		assertion = uiValidateSources(visible, custom)
		return assertion == nil, nil
	})
	if err != nil {
		return fmt.Errorf("%w: %v", err, assertion)
	}
	return nil
}

func uiSourceSwitch(s *Session, label string) (Node, error) {
	return uiWaitNode(s, label+" enabled switch", func(n Node) bool {
		return n.Label == label && n.Role == "switch" && n.Supports("press") && !slices.Contains(n.States, "disabled")
	})
}

func uiSourceToggle(s *Session, label string, enable bool) error {
	n, err := uiSourceSwitch(s, label)
	if err != nil {
		return err
	}
	if slices.Contains(n.States, "checked") == enable {
		return fmt.Errorf("%s source switch was already %t before explicitly changing it", label, enable)
	}
	if err = s.Client.Act(s.Case.Ctx, s.Window, n.ID, "press", nil); err != nil {
		return err
	}
	_, err = uiWaitNode(s, label+" confirmed switch", func(n Node) bool {
		return n.Label == label && n.Role == "switch" && slices.Contains(n.States, "checked") == enable &&
			!slices.Contains(n.States, "disabled")
	})
	return err
}

func uiSourceRejected(s *Session) error {
	c := s.Case
	path := uiSettingsPath(c)
	keep, err := readFixtureFile(c.Ctx, path)
	if err != nil {
		return err
	}
	initial, err := uiSourceSwitch(s, "Codex")
	if err != nil {
		return err
	}
	unlock, err := uiHoldSettingsForRead(path)
	if err != nil {
		return err
	}
	defer unlock()
	if err = s.Client.Act(c.Ctx, s.Window, initial.ID, "press", nil); err != nil {
		return err
	}
	alert, err := uiWaitNode(s, "real settings file replacement rejection", func(n Node) bool {
		return n.Role == "alert" && strings.Contains(n.Label, "原子替换")
	})
	if err != nil {
		return err
	}
	codex, err := uiSourceSwitch(s, "Codex")
	if err != nil {
		return err
	}
	next, err := uiSourceSwitch(s, "WorkBuddy")
	if err != nil {
		return err
	}
	if alert.Bounds.Y <= codex.Bounds.Y || alert.Bounds.Y >= next.Bounds.Y ||
		slices.Contains(initial.States, "checked") != slices.Contains(codex.States, "checked") {
		return fmt.Errorf("save error not placed in the Codex row or toggle not restored: alert=%+v, Codex=%+v, WorkBuddy=%+v", alert.Bounds, codex.Bounds, next.Bounds)
	}
	still, err := readFixtureFile(c.Ctx, path)
	if err != nil {
		return err
	}
	if !bytes.Equal(keep, still) {
		return fmt.Errorf("rejected source toggle replaced settings")
	}
	if err = s.Capture("source-save-rejected.png"); err != nil {
		return err
	}
	c.Record("source_save_rejected_control_and_alert_bounds", []Rect{codex.Bounds, alert.Bounds, next.Bounds})
	c.Prove("source_save_rejected_error_is_row_scoped", "对隔离 settings.toml 拒绝删除共享，Codex 总开关触发真实原子替换失败。唯一异常位于 Codex 与下一应用行之间，开关回滚，文件字节不变。")
	return nil
}

func uiSourceIntervalChoices(s *Session) error {
	c := s.Case
	selectBox, err := uiWaitNode(s, "native source interval menu", func(n Node) bool {
		return n.Label == "Automatic read interval" && (n.Role == "popUpButton" || n.Role == "comboBox" || n.Role == "button")
	})
	if err != nil {
		return err
	}
	x, y := selectBox.Bounds.Center()
	if err = s.Click(x, y); err != nil {
		return err
	}
	choices := []string{"5s", "10s", "30s", "1m", "5m", "10m"}
	for _, label := range choices {
		if _, err = uiWaitNode(s, "native read interval "+label, func(n Node) bool {
			return n.Label == label && n.Supports("press")
		}); err != nil {
			return err
		}
	}
	if err = s.Key("Escape"); err != nil {
		return err
	}
	c.Record("native_read_interval_choices", choices)
	return nil
}

func uiResetSettled(cfg *settings.SourceConfig) bool {
	return cfg != nil && !cfg.Enabled && cfg.AutoDiscover && cfg.Dir == nil && !cfg.LegacyFormat &&
		len(cfg.ExcludedAutoPaths) == 0 && len(cfg.AdditionalPaths) == 0
}
