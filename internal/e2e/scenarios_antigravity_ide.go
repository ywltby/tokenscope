package e2e

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

func uiAntigravityIDE(c *Case) error {
	if err := uiSeed(c, func(opts *settings.Settings) { opts.CollectIntervalSecs = uiPtr(uint32(600)) }); err != nil {
		return err
	}
	dir := filepath.Join(c.Root, "sources", "antigravity-ide", "conversations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(c.Repo, "testdata", "fixtures", "antigravity-ide", "direct.pb"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-direct.pb"), raw, 0600); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err := uiWaitHiddenSources(s, 0, uiLegacyIDEName); err != nil {
		return err
	}
	if err := businessAppFilter(s, "Codex"); err != nil {
		return err
	}
	if err := uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if _, err := uiWaitNode(s, "legacy IDE source switch default off", func(n Node) bool {
		return n.Label == uiLegacyIDEName && n.Role == "switch" && n.Supports("press") &&
			!slices.Contains(n.States, "checked") && !slices.Contains(n.States, "disabled")
	}); err != nil {
		return err
	}
	// The file is present from the start. Its data must remain invisible while
	// the source is in its default state, which is not authorized to probe it.
	if err := uiEventually(c.Ctx, 12*time.Second, "disabled legacy IDE remains unread in history", func() (bool, error) {
		requests, tokens, available, err := legacyIDEHistory(c)
		if err != nil {
			return false, err
		}
		return available && requests == 0 && tokens == 0, nil
	}); err != nil {
		return err
	}
	for _, action := range []string{"Cancel", "Enable and read"} {
		n, err := uiSourceSwitch(s, uiLegacyIDEName)
		if err != nil {
			return err
		}
		if slices.Contains(n.States, "checked") {
			return errors.New("legacy IDE was enabled before confirmation")
		}
		if err := s.Client.Act(c.Ctx, s.Window, n.ID, "press", nil); err != nil {
			return err
		}
		if _, err := s.Wait("Enable usage tracking for Antigravity IDE 1.16.5?"); err != nil {
			return err
		}
		if action == "Cancel" {
			if err := s.Capture("legacy-ide-authorization.png"); err != nil {
				return err
			}
		}
		if err := s.Press(action); err != nil {
			return err
		}
		if err := s.WaitGone("Enable usage tracking for Antigravity IDE 1.16.5?"); err != nil {
			return err
		}
		if action == "Cancel" {
			if _, err := waitLegacyIDESettings(c.Ctx, uiSettingsPath(c), false); err != nil {
				return err
			}
		}
	}
	if _, err := waitLegacyIDESettings(c.Ctx, uiSettingsPath(c), true); err != nil {
		return err
	}
	if err := s.Press("Summary"); err != nil {
		return err
	}
	if err := uiEventually(c.Ctx, 15*time.Second, "enabled legacy IDE direct read reaches history", func() (bool, error) {
		requests, tokens, available, err := legacyIDEHistory(c)
		return err == nil && available && requests == 1 && tokens == 117, err
	}); err != nil {
		return err
	}
	if _, err := uiWaitNode(s, "previous app filter retained", func(n Node) bool {
		return n.Role == "radio" && n.Label == "Codex" && slices.Contains(n.States, "checked")
	}); err != nil {
		return err
	}
	if err := businessAppFilter(s, uiLegacyIDEName); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 1, 15*time.Second); err != nil {
		return err
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	if tokens, ok := uiMetric(nodes, "Total tokens"); !ok || tokens.Label != "117" {
		return fmt.Errorf("direct-read token total = %+v, want 117", tokens)
	}
	for _, label := range []string{"Antigravity CLI", uiLegacyIDEName} {
		if _, ok := uiNamedRole(nodes, label, "radio"); !ok {
			return fmt.Errorf("legacy IDE filter missing or not distinct from its CLI peer: %s", label)
		}
	}
	c.check("antigravity_ide_direct_read_after_opt_in", true,
		"取消后保持关闭，确认后保留 Codex 筛选并立即采入 Antigravity IDE 1.16.5 的合成用量。切换到它的应用筛选可见 1 个请求与 117 token。")

	if err := uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if err := uiSourceToggle(s, uiLegacyIDEName, false); err != nil {
		return err
	}
	if _, err := waitLegacyIDESettings(c.Ctx, uiSettingsPath(c), false); err != nil {
		return err
	}
	if err := s.Press("Summary"); err != nil {
		return err
	}
	if err := uiWaitHiddenSources(s, 0, uiLegacyIDEName); err != nil {
		return err
	}
	if err := uiClose(s); err != nil {
		return err
	}

	// Make the synthetic fixture unavailable before restarting. Restoring
	// the total on re-enable must only depend on the saved facts.
	if err := os.Rename(filepath.Join(dir, "fixture-direct.pb"), filepath.Join(dir, "fixture-direct.off")); err != nil {
		return err
	}
	s, err = c.Start()
	if err != nil {
		return err
	}
	if err := uiWaitHiddenSources(s, 0, uiLegacyIDEName); err != nil {
		return err
	}
	if requests, tokens, available, err := legacyIDEHistory(c); err != nil || !available || requests != 1 || tokens != 117 {
		return fmt.Errorf("saved usage after restart = %d requests, %d tokens: %v", requests, tokens, err)
	}
	if err := uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if _, err := uiWaitNode(s, "legacy IDE switch remains off after restart", func(n Node) bool {
		return n.Label == uiLegacyIDEName && n.Role == "switch" &&
			!slices.Contains(n.States, "checked") && !slices.Contains(n.States, "disabled")
	}); err != nil {
		return err
	}
	if err := s.Press(uiLegacyIDEName); err != nil {
		return err
	}
	if _, err := s.Wait("Enable usage tracking for Antigravity IDE 1.16.5?"); err != nil {
		return err
	}
	if err := s.Press("Enable and read"); err != nil {
		return err
	}
	if _, err := waitLegacyIDESettings(c.Ctx, uiSettingsPath(c), true); err != nil {
		return err
	}
	if err := s.Press("Summary"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 1, 12*time.Second); err != nil {
		return err
	}
	nodes, err = s.Tree()
	if err != nil {
		return err
	}
	if tokens, ok := uiMetric(nodes, "Total tokens"); !ok || tokens.Label != "117" {
		return fmt.Errorf("restored tokens = %+v, want 117", tokens)
	}
	if _, ok := uiNamedRole(nodes, uiLegacyIDEName, "radio"); !ok {
		return errors.New("re-enabled IDE filter missing")
	}
	c.check("antigravity_ide_history_survives_disable_and_restart", true,
		"关闭后图标和用量隐藏，重启仍关闭。隔离库保留 1 个请求与 117 token，移开合成文件后再次授权仍能恢复原有用量。")
	return uiClose(s)
}

func waitLegacyIDESettings(ctx context.Context, path string, want bool) (settings.Settings, error) {
	var got settings.Settings
	err := uiEventually(ctx, 8*time.Second, "legacy IDE source switch reached disk", func() (bool, error) {
		var err error
		got, err = loadBusinessSettings(ctx, path)
		return err == nil && (got.Sources.AntigravityIDE != nil && got.Sources.AntigravityIDE.Enabled) == want, err
	})
	return got, err
}

func legacyIDEHistory(c *Case) (requests int, tokens int64, available bool, err error) {
	path := filepath.Join(c.Data, "history.db")
	if _, statErr := os.Stat(path); errors.Is(statErr, fs.ErrNotExist) {
		return 0, 0, false, nil
	} else if statErr != nil {
		return 0, 0, false, statErr
	}
	db, err := sqliteengine.OpenReadOnly(path, time.Second)
	if err != nil {
		return 0, 0, false, nil
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	err = db.QueryRowContext(c.Ctx, `SELECT count(*),
		coalesce(sum(CAST(input_tokens AS INTEGER)+CAST(output_tokens AS INTEGER)+CAST(cache_write_tokens AS INTEGER)+CAST(cache_read_tokens AS INTEGER)),0)
		FROM usage_events WHERE app='antigravity-ide'`).Scan(&requests, &tokens)
	if err != nil {
		return 0, 0, false, err
	}
	return requests, tokens, true, nil
}
