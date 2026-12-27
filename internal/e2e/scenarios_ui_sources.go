package e2e

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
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
	if err := seedPrivacyDSH(c); err != nil {
		return err
	}
	if err := seedPrivacyMiMo(c); err != nil {
		return err
	}
	if err := seedPrivacyQoder(c); err != nil {
		return err
	}
	if err := seedPrivacyOpenCode(c); err != nil {
		return err
	}
	// Both Qoder fixtures record two requests, even though only one has per-request usage.
	const seededRequests = 1 + 2 + 2 + 1 + 1 + 2 + 2 + 1 // Claude, CodeBuddy, ZCode, DSH, MiMo, Qoder, Qoder CN, OpenCode.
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
	if err = uiSourceToggle(s, "Xiaomi MiMo", false); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "DeepSeek Harness", false); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "ZCode", false); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "Qoder", false); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "Qoder CN", false); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "OpenCode", false); err != nil {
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
			prefs.Sources.MiMo != nil && !prefs.Sources.MiMo.Enabled &&
			prefs.Sources.DeepSeekHarness != nil && !prefs.Sources.DeepSeekHarness.Enabled && prefs.Sources.ZCode != nil && !prefs.Sources.ZCode.Enabled &&
			prefs.Sources.Qoder != nil && !prefs.Sources.Qoder.Enabled && prefs.Sources.QoderCN != nil && !prefs.Sources.QoderCN.Enabled && prefs.Sources.OpenCode != nil && !prefs.Sources.OpenCode.Enabled, err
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
	hidden := []string{"Claude Code", "CodeBuddy CLI", "WorkBuddy AI", "DeepSeek Harness", "ZCode", "Xiaomi MiMo", "Qoder", "Qoder CN", "OpenCode", uiLegacyIDEName}
	if err = uiWaitHiddenSources(s, 0, hidden...); err != nil {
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
	if err = uiWaitHiddenSources(s, 0, hidden...); err != nil {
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
	if err = uiSourceToggle(s, "Xiaomi MiMo", true); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "DeepSeek Harness", true); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "ZCode", true); err != nil {
		return fmt.Errorf("ZCode switch did not retain the disabled setting across restart: %w", err)
	}
	if err = uiSourceToggle(s, "Qoder", true); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "Qoder CN", true); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "OpenCode", true); err != nil {
		return err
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
	if err = uiRevealEffectiveSourcePath(s, "effective OpenCode database file", privacyOpenCodePath(c)); err != nil {
		return err
	}
	if err = uiRevealEffectiveSourcePath(s, "effective MiMo database file", privacyMiMoPath(c)); err != nil {
		return err
	}
	if err = uiRevealEffectiveSourcePath(s, "effective ZCode database file", privacyZCodePath(c)); err != nil {
		return err
	}
	if err = uiRevealEffectiveSourcePath(s, "effective Qoder projects directory", filepath.Join(c.Root, "sources", "qoder", "projects")); err != nil {
		return err
	}
	if err = uiRevealEffectiveSourcePath(s, "effective Qoder CN projects directory", filepath.Join(c.Root, "sources", "qoder-cn", "projects")); err != nil {
		return err
	}
	expected := filepath.ToSlash(uiDefaultClaude(c))
	if err = uiRevealEffectiveSourcePath(s, "effective default Claude projects directory", expected); err != nil {
		return err
	}
	codeBuddyRoot := filepath.Join(c.Root, "sources", "codebuddy-cli", "projects")
	if err = uiRevealEffectiveSourcePath(s, "isolated CodeBuddy projects directory", codeBuddyRoot); err != nil {
		return err
	}
	if err = s.Press("Summary"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, seededRequests+3, 14*time.Second); err != nil {
		return err
	}
	if err = checkOpenCode(s); err != nil {
		return err
	}
	if err = businessHoverSettings(s, "120", "Includes 30 tokens reported only in OpenCode session totals. They count toward all-time and app totals but cannot be attributed to requests, dates, models or projects.", "opencode-balance"); err != nil {
		return err
	}
	if err = businessHoverSettings(s, "fixture-open", "Reasoning effort  high", "opencode-settings"); err != nil {
		return err
	}
	if err = businessAppFilter(s, "DeepSeek Harness"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 8*time.Second); err != nil {
		return err
	}
	if err = businessHoverSettings(s, "fixture-dsh", "Reasoning effort  high", "dsh-settings"); err != nil {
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
	c.Prove("source_paths_management_contract", "原生读取间隔置顶，十三个应用各一个总开关。取消不写入设置，确认只恢复 Claude 发现规则。重启后保留旧请求和开关状态，重新启用 CodeBuddy CLI 后采集新增步骤。技术详情显示 MiMo、Qoder、OpenCode 等来源的生效路径。")
	if err := uiClose(s); err != nil {
		return err
	}
	if err := c.Subcase("zcode-diagnostic-recovery", uiZCodeDiagnosticRecovery); err != nil {
		return err
	}
	if err := c.Subcase("zcode-missing-return", uiZCodeMissingReturn); err != nil {
		return err
	}
	if err := c.Subcase("codebuddy-path-return", func(c *Case) error { return uiCodeBuddyPathRecovery(c, true) }); err != nil {
		return err
	}
	return c.Subcase("codebuddy-path-only", func(c *Case) error { return uiCodeBuddyPathRecovery(c, false) })
}

// Technical details can be taller than the native viewport. Let the shared
// scroll driver find an offscreen label and require it to become visible.
func uiRevealEffectiveSourcePath(s *Session, description, expected string) error {
	expected = filepath.ToSlash(expected)
	_, err := businessSeek(s, description, "", func(nodes []Node, window Window) (Node, bool) {
		var offscreen Node
		for _, n := range nodes {
			if n.Role != "text" || !strings.EqualFold(filepath.ToSlash(n.Label), expected) {
				continue
			}
			if businessInWindow(n, window) {
				return n, true
			}
			offscreen = n
		}
		return offscreen, offscreen.ID != ""
	})
	return err
}

func uiZCodeMissingReturn(c *Case) error {
	const secondName, staticName = "zcode-returned", "codebuddy-diagnostic-file"
	secondRoot := filepath.Join(c.Root, "sources", secondName)
	secondPath := filepath.Join(secondRoot, "cli", "db", "db.sqlite")
	wrongType := filepath.Join(c.Root, "sources", staticName)
	if err := uiSeed(c, func(p *settings.Settings) {
		p.CollectIntervalSecs = uiPtr(uint32(5))
		zcode, codebuddy := settings.DefaultSourceConfig(), settings.DefaultSourceConfig()
		zcode.AdditionalPaths = []settings.AdditionalSourcePath{{Path: secondRoot, Enabled: true}}
		codebuddy.AdditionalPaths = []settings.AdditionalSourcePath{{Path: wrongType, Enabled: true}}
		p.Sources.ZCode, p.Sources.CodeBuddyCLI = &zcode, &codebuddy
	}); err != nil {
		return err
	}
	if err := os.WriteFile(wrongType, nil, 0600); err != nil {
		return err
	}
	if err := uiSeedZCodeNoticeLedger(c, privacyZCodePath(c), "before", 6); err != nil {
		return err
	}
	// Prepare a complete ledger outside the configured filename. The single
	// rename below ensures the scheduler cannot observe a half-created DB.
	staged := secondPath + ".returning"
	if err := uiSeedZCodeNoticeLedger(c, staged, "returned", 1); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err := uiWaitRequests(s, 6, 12*time.Second); err != nil {
		return err
	}
	missing := func(n Node) bool {
		return strings.Contains(n.Label, "ZCode database not found: ") && strings.Contains(n.Label, secondName)
	}
	static := func(n Node) bool {
		return strings.Contains(n.Label, "CodeBuddy CLI data path is not a directory: ") && strings.Contains(n.Label, staticName)
	}
	if err := uiShowSourceNotices(s, "Summary", missing, static); err != nil {
		return err
	}
	if err := businessGoSettings(s, "Data sources"); err != nil {
		return err
	}
	if err := uiShowSourceNotices(s, "Settings", missing, static); err != nil {
		return err
	}
	if err := s.Capture("zcode-settings-missing.png"); err != nil {
		return err
	}
	if err := os.Rename(staged, secondPath); err != nil {
		return err
	}
	// Keep Settings open without manually refreshing or navigating while the
	// actual background scheduler notices the configured ledger's return.
	if err := uiWaitSourceRecovered(s, "Settings", missing, static); err != nil {
		return err
	}
	if err := s.Capture("zcode-settings-returned.png"); err != nil {
		return err
	}
	if err := businessGoSummary(s); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 7, 12*time.Second); err != nil {
		return err
	}
	if err := uiWaitSourceRecovered(s, "Summary", missing, static); err != nil {
		return err
	}
	if err := s.Capture("zcode-summary-returned.png"); err != nil {
		return err
	}
	c.Record("zcode_configured_ledger_return", map[string]any{
		"requests_before": 6, "requests_after": 7, "missing_notices_cleared_in_both_pages": true, "codebuddy_notice_retained": true,
	})
	c.check("zcode_configured_ledger_returned_in_background", true,
		"While Settings stayed open, the scheduler collected the returning configured ZCode ledger, removed its missing notice on both pages, and kept the unrelated CodeBuddy path notice.")
	return uiClose(s)
}

func uiCodeBuddyPathRecovery(c *Case, withRequest bool) error {
	const badName, staticName = "cb-returning", "zcode-unrelated"
	projects := filepath.Join(c.Root, "sources", badName)
	staticPath := filepath.Join(c.Root, "sources", staticName)
	if err := uiSeed(c, func(p *settings.Settings) {
		p.CollectIntervalSecs = uiPtr(uint32(5))
		cb, z := settings.DefaultSourceConfig(), settings.DefaultSourceConfig()
		cb.AdditionalPaths = []settings.AdditionalSourcePath{{Path: projects, Enabled: true}}
		z.AdditionalPaths = []settings.AdditionalSourcePath{{Path: staticPath, Enabled: true}}
		p.Sources.CodeBuddyCLI, p.Sources.ZCode = &cb, &z
	}); err != nil {
		return err
	}
	if err := os.WriteFile(projects, nil, 0600); err != nil {
		return err
	}
	initial, expected := 405, 405
	line := `{"type":"message","role":"user"}`
	if withRequest {
		initial, expected = 6, 7
		line = fmt.Sprintf(`{"type":"message","role":"assistant","sessionId":"new","id":"event","timestamp":%d,"providerData":{"model":"returned","usage":{"inputTokens":7,"outputTokens":3}}}`, time.Now().Add(-time.Minute).UnixMilli())
	}
	if err := uiSeedZCodeNoticeLedger(c, privacyZCodePath(c), "cb-before", initial); err != nil {
		return err
	}
	ready := projects + ".ready"
	if err := os.MkdirAll(filepath.Join(ready, "p"), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(ready, "p", "main.jsonl"), []byte(line+"\n"), 0600); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err := uiWaitRequests(s, initial, 14*time.Second); err != nil {
		return err
	}
	wrong := func(n Node) bool {
		return strings.Contains(n.Label, "CodeBuddy CLI data path is not a directory: ") && strings.Contains(n.Label, badName)
	}
	unrelated := func(n Node) bool {
		return strings.Contains(n.Label, "ZCode database not found: ") && strings.Contains(n.Label, staticName)
	}
	if err := uiShowSourceNotices(s, "Summary", wrong, unrelated); err != nil {
		return err
	}
	const table, anchorModel = "Request details", "zcode-return-model-191"
	var before recoveryAnchorSample
	if !withRequest {
		row, err := businessFindRow(s, table, "request on the second page before CodeBuddy recovery", func(row businessTableRow) bool {
			return slices.Contains(row.Text, anchorModel)
		})
		if err != nil {
			return err
		}
		before, err = uiSettledRecoveryAnchor(s, table, row.Node.ID, anchorModel)
		c.Record("codebuddy_anchor_before", before)
		if err != nil {
			return err
		}
	}
	if err := businessGoSettings(s, "Data sources"); err != nil {
		return err
	}
	if err := uiShowSourceNotices(s, "Settings", wrong, unrelated); err != nil {
		return err
	}
	if err := s.Capture("codebuddy-before.png"); err != nil {
		return err
	}
	if err := os.Rename(projects, projects+".old"); err != nil {
		return err
	}
	if err := os.Rename(ready, projects); err != nil {
		return err
	}
	// Stay on Settings. The scheduled collector alone must reconcile the
	// shared discovery state, including when the file has no usage.
	stale := func(n Node) bool {
		return strings.Contains(n.Label, badName) || strings.Contains(n.Label, "CodeBuddy 会话根不可读")
	}
	if err := uiWaitSourceRecovered(s, "Settings", stale, unrelated); err != nil {
		return err
	}
	if err := s.Capture("codebuddy-settings-recovered.png"); err != nil {
		return err
	}
	if err := businessGoSummary(s); err != nil {
		return err
	}
	if !withRequest {
		after, err := uiSettledRecoveryAnchor(s, table, before.RowID, anchorModel)
		c.Record("codebuddy_anchor_after", after)
		if err != nil {
			return err
		}
		if !before.preserves(after) {
			return fmt.Errorf("CodeBuddy discovery moved a frozen page: %+v -> %+v", before, after)
		}
		if _, err := businessFindRow(s, table, "request beyond the previous page", func(row businessTableRow) bool {
			return slices.Contains(row.Text, "zcode-return-model-1")
		}); err != nil {
			return err
		}
		if _, err := businessReveal(s, "Refresh", func(n Node) bool { return n.Role == "button" }); err != nil {
			return err
		}
	}
	if err := uiWaitRequests(s, expected, 12*time.Second); err != nil {
		return err
	}
	if err := uiWaitSourceRecovered(s, "Summary", stale, unrelated); err != nil {
		return err
	}
	if err := s.Capture("codebuddy-summary-recovered.png"); err != nil {
		return err
	}
	c.Record("codebuddy_path_return", map[string]any{
		"requests_before": initial, "requests_after": expected, "zcode_notice_retained": true,
		"cleared_on_both_pages": true, "retained_page_checked": !withRequest,
	})
	c.check("codebuddy_path_recovered", true, "The scheduler cleared the CodeBuddy path fault on both pages and retained the independent ZCode notice.")
	return uiClose(s)
}

func uiShowSourceNotices(s *Session, page string, recovering, other func(Node) bool) error {
	const label = "Expand notices"
	if _, err := s.Wait(label); err != nil {
		return err
	}
	if err := businessPress(s, label); err != nil {
		return err
	}
	seekNotice := func(description string, match func(Node) bool) error {
		_, err := businessSeek(s, description, "", func(nodes []Node, w Window) (Node, bool) {
			var fallback Node
			for _, n := range nodes {
				if match(n) {
					if businessInWindow(n, w) {
						return n, true
					}
					fallback = n
				}
			}
			return fallback, fallback.ID != ""
		})
		return err
	}
	if err := seekNotice("temporary source notice in "+page, recovering); err != nil {
		return err
	}
	return seekNotice("independent source notice in "+page, other)
}

func uiWaitSourceRecovered(s *Session, page string, recovered, other func(Node) bool) error {
	return uiEventually(s.Case.Ctx, 14*time.Second, "scheduled source recovery in "+page, func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		// Remounting Summary collapses the list. Its independent price
		// notice must remain alongside the unrelated source diagnostic.
		if slices.ContainsFunc(nodes, func(n Node) bool { return n.Label == "Expand notices" }) {
			return false, businessPress(s, "Expand notices")
		}
		n, found := uiFind(nodes, other)
		if !found || slices.ContainsFunc(nodes, recovered) {
			return false, nil
		}
		labels := []string{n.Label}
		if page == "Summary" {
			price, ok := uiFind(nodes, func(n Node) bool { return n.Label == "No usable pricing. Sync online to estimate cost." })
			if !ok {
				return false, nil
			}
			labels = append(labels, price.Label)
		}
		s.Case.Record("source_notices_kept_"+strings.ToLower(page), labels)
		return true, nil
	})
}

func uiSeedZCodeNoticeLedger(c *Case, path, prefix string, rows int) error {
	if err := privacyRequireFreshSQLite(path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(c.Ctx, `CREATE TABLE model_usage (
	id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER,
	status TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
	cache_creation_input_tokens INTEGER);`)
	if err == nil {
		_, err = db.ExecContext(c.Ctx, `
WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n < ?)
INSERT INTO model_usage SELECT ? || '-' || n, 'zcode-return', 'zcode-return-model-' || n,
	? + n, 'completed', 40, 3, 0, 0 FROM nums;`, rows, prefix, time.Now().Add(-time.Minute).UnixMilli())
	}
	return errors.Join(err, db.Close())
}

func uiZCodeDiagnosticRecovery(c *Case) error {
	if err := uiSeed(c, func(p *settings.Settings) { p.CollectIntervalSecs = uiPtr(uint32(5)) }); err != nil {
		return err
	}
	if err := seedPrivacyZCode(c); err != nil {
		return err
	}
	path := privacyZCodePath(c)
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		return err
	}
	const requests = 405
	_, err = db.ExecContext(c.Ctx, `
WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n < ?)
INSERT INTO model_usage SELECT 'recovery-' || n, 'zcode-recovery', 'recovery-model-' || n,
	1796169601000 + n, 'completed', 40, 3, 0, 0 FROM nums;`, requests-2)
	if err := errors.Join(err, db.Close()); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err := uiWaitRequests(s, requests, 14*time.Second); err != nil {
		return err
	}
	writer, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() {
		if writer != nil {
			_ = writer.Close()
		}
	}()
	if err := s.Press("Refresh"); err != nil {
		return err
	}
	const busy = "The ZCode database is busy"
	if _, err := uiWaitNode(s, "ZCode busy in the summary", func(n Node) bool { return strings.Contains(n.Label, busy) }); err != nil {
		return err
	}
	const tableLabel, anchorModel = "Request details", "recovery-model-191"
	anchor, err := businessFindRow(s, tableLabel, "ZCode request on the second page", func(row businessTableRow) bool {
		return slices.Contains(row.Text, anchorModel)
	})
	if err != nil {
		return err
	}
	before, err := uiSettledRecoveryAnchor(s, tableLabel, anchor.Node.ID, anchorModel)
	c.Record("zcode_anchor_before_recovery", before)
	if err != nil {
		return err
	}
	if err := businessGoSettings(s, "Data sources"); err != nil {
		return err
	}
	if _, err := uiWaitNode(s, "ZCode busy in Settings", func(n Node) bool { return strings.Contains(n.Label, busy) }); err != nil {
		return err
	}
	if err := s.Capture("zcode-settings-busy.png"); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	writer = nil
	waitClear := func(page string) error {
		return uiEventually(c.Ctx, 14*time.Second, "scheduled ZCode recovery in "+page, func() (bool, error) {
			nodes, err := s.Tree()
			return !slices.ContainsFunc(nodes, func(n Node) bool { return strings.Contains(n.Label, busy) }), err
		})
	}
	// Do not press Refresh or switch pages while waiting for the settings
	// notice to clear. That must be done by the actual 5-second scheduler.
	if err := waitClear("Settings"); err != nil {
		return err
	}
	if err := s.Capture("zcode-settings-recovered.png"); err != nil {
		return err
	}
	if err := businessGoSummary(s); err != nil {
		return err
	}
	after, err := uiSettledRecoveryAnchor(s, tableLabel, anchor.Node.ID, anchorModel)
	c.Record("zcode_anchor_after_recovery", after)
	if err != nil {
		return err
	}
	if !before.preserves(after) {
		return fmt.Errorf("ZCode request lost its retained viewport anchor: before=%+v, after=%+v", before, after)
	}
	if _, err := businessFindRow(s, tableLabel, "ZCode request after the old page cursor", func(row businessTableRow) bool {
		return slices.Contains(row.Text, "zcode-fixture-model")
	}); err != nil {
		return err
	}
	if _, err := businessReveal(s, "Refresh", func(n Node) bool { return n.Role == "button" }); err != nil {
		return err
	}
	if err := waitClear("Summary"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, requests, 8*time.Second); err != nil {
		return err
	}
	if err := s.Capture("zcode-summary-recovered.png"); err != nil {
		return err
	}
	c.Record("zcode_diagnostic_recovery", map[string]any{
		"requests_before_and_after": requests, "anchor_model": anchorModel, "row_id": anchor.Node.ID,
		"anchor_relative_y_before": before.innerY(), "anchor_relative_y_after": after.innerY(), "later_page_readable": true,
	})
	c.check("zcode_diagnostic_recovery_without_usage_change", true,
		"Held and released the synthetic ZCode DB. The scheduler cleared both native notices without new usage, and the old page/scroll position and later rows remained usable.")
	return uiClose(s)
}

type recoveryAnchorSample struct {
	RowID                 string  `json:"row_id"`
	TableID               string  `json:"table_id"`
	ViewportID            string  `json:"viewport_id"`
	Row                   Rect    `json:"row_bounds"`
	Table                 Rect    `json:"table_bounds"`
	Viewport              Rect    `json:"viewport_bounds"`
	OuterHeadingY         float64 `json:"outer_heading_y_relative_to_root"`
	OuterHeadingAvailable bool    `json:"outer_heading_available"`
}

func (a recoveryAnchorSample) innerY() float64 { return a.Row.Y - a.Viewport.Y }

func (a recoveryAnchorSample) preserves(b recoveryAnchorSample) bool {
	return a.RowID != "" && a.RowID == b.RowID && a.TableID == b.TableID && a.ViewportID == b.ViewportID &&
		math.Abs(a.innerY()-b.innerY()) <= 3
}

func uiSettledRecoveryAnchor(s *Session, table, rowID, model string) (recoveryAnchorSample, error) {
	w, err := uiWindow(s)
	if err != nil {
		return recoveryAnchorSample{}, err
	}
	var row recoveryAnchorSample
	var sameSince time.Time
	// MyGo glides a wheel notch for 150 ms. The row can first be visible
	// before it settles. Sample the row and its own viewport from the same
	// tree, and require a full glide interval with no geometry changes.
	err = uiEventually(s.Case.Ctx, 6*time.Second, "settled visible ZCode request "+model, func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		now := time.Now()
		sample, ok := uiRecoveryAnchorInTree(nodes, w, table, rowID, model)
		if !ok {
			sameSince = time.Time{}
			return false, nil
		}
		if sample != row || sameSince.IsZero() {
			row, sameSince = sample, now
			return false, nil
		}
		return now.Sub(sameSince) >= 150*time.Millisecond, nil
	})
	return row, err
}

func uiRecoveryAnchorInTree(nodes []Node, w Window, tableLabel, rowID, model string) (recoveryAnchorSample, bool) {
	table, rows := businessTable(nodes, tableLabel)
	byID := businessNodesByID(nodes)
	for _, r := range rows {
		if r.Node.ID != rowID || !slices.Contains(r.Text, model) || !businessInWindow(r.Node, w) {
			continue
		}
		viewport := byID[r.Node.Parent]
		if viewport.Role == "listItem" {
			viewport = byID[viewport.Parent]
		}
		row := r.Node.Bounds
		if viewport.Role != "group" || viewport.Parent != table.ID || !businessInWindow(viewport, w) ||
			row.Y < max(53, viewport.Bounds.Y) ||
			row.Y+row.Height > min(w.ContentBounds.Height, viewport.Bounds.Y+viewport.Bounds.Height) {
			continue
		}
		sample := recoveryAnchorSample{RowID: rowID, TableID: table.ID, ViewportID: viewport.ID,
			Row: row, Table: table.Bounds, Viewport: viewport.Bounds}
		// Removing a notice can move the enclosing page and table. Keep
		// those coordinates as evidence, not as the inner list's scroll.
		root := byID[table.Parent]
		for _, n := range nodes {
			if root.Role == "scroll" && n.Parent == root.ID && n.Role == "heading" && n.Label == root.Label {
				sample.OuterHeadingY, sample.OuterHeadingAvailable = n.Bounds.Y-root.Bounds.Y, true
				break
			}
		}
		return sample, true
	}
	return recoveryAnchorSample{}, false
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
	err := uiEventually(s.Case.Ctx, 8*time.Second, "ten compact data source controls", func() (bool, error) {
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

func uiWaitHiddenSources(s *Session, requests int, hidden ...string) error {
	return uiEventually(s.Case.Ctx, 12*time.Second, fmt.Sprintf("all enabled apps, %d requests, hidden %v", requests, hidden), func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		all, ok := uiNamedRole(nodes, "All apps", "radio")
		if !ok || !slices.Contains(all.States, "checked") {
			return false, nil
		}
		for _, name := range hidden {
			if _, found := uiNamedRole(nodes, name, "radio"); found {
				return false, nil
			}
		}
		n, found := uiRequestMetric(nodes)
		if requests > 0 {
			return found && n == requests, nil
		}
		_, empty := uiFind(nodes, func(n Node) bool { return n.Label == "No usage in this range" })
		return empty && (!found || n == 0), nil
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
