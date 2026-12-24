package e2e

import (
	"context"
	"encoding/base64"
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

// This is the synthetic 1.16.5 conversation also used by the source unit
// tests. It decrypts to one response with 117 tokens; it contains no real
// user paths or conversation content.
const legacyIDEConversationFixture = "AQIDBAUGBwgJCgsMP0hH9GuM8Mn3m5vo1Ca3zpUG0fMo+9Ch3hPM4MMBkjMWtg5UuS5mY+SgRIYes+y0KTX22o3RlbHAPp12mP+Qh7ynHydTjznutt0A5Ez/MR/mQR3woQXnFWvaNzyIGyRmHGapA+NsehNpiVh8IdY1VzWwmjL/QN70N/kVkfPyykL9iDYD9cvb2GSAzjOUmf3aF17oo3HUsNBOpDFLbKcFcD+jkFnLbeSquw=="

func uiAntigravityIDE(c *Case) error {
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	dir := filepath.Join(c.Root, "sources", "antigravity-ide", "conversations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	raw, err := base64.StdEncoding.DecodeString(legacyIDEConversationFixture)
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
	if err := uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if _, err := uiWaitNode(s, "legacy IDE source switch default off", func(n Node) bool {
		return n.Label == "Antigravity IDE" && n.Role == "switch" && n.Supports("press") &&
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
	if err := uiSourceToggle(s, "Antigravity IDE", true); err != nil {
		return err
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
	for _, label := range []string{"Antigravity CLI", "Antigravity IDE"} {
		if _, ok := uiNamedRole(nodes, label, "radio"); !ok {
			return fmt.Errorf("legacy IDE filter missing or not distinct from its CLI peer: %s", label)
		}
	}
	if err := businessAppFilter(s, "Antigravity IDE"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 1, 8*time.Second); err != nil {
		return err
	}
	c.check("antigravity_ide_direct_read_after_opt_in", true,
		"默认关闭的旧版 Antigravity IDE 来源在开启后直接读取合成 .pb，摘要显示 1 个请求与 117 token，应用筛选与 CLI 分列。")

	if err := uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if err := uiSourceToggle(s, "Antigravity IDE", false); err != nil {
		return err
	}
	if _, err := waitLegacyIDESettings(c.Ctx, uiSettingsPath(c), false); err != nil {
		return err
	}
	if err := s.Press("Summary"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 1, 8*time.Second); err != nil {
		return fmt.Errorf("disabling the legacy IDE source removed saved usage: %w", err)
	}
	if err := uiClose(s); err != nil {
		return err
	}

	s, err = c.Start()
	if err != nil {
		return err
	}
	if err := uiWaitRequests(s, 1, 12*time.Second); err != nil {
		return fmt.Errorf("restart did not retain saved legacy IDE usage: %w", err)
	}
	if err := uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if _, err := uiWaitNode(s, "legacy IDE switch remains off after restart", func(n Node) bool {
		return n.Label == "Antigravity IDE" && n.Role == "switch" &&
			!slices.Contains(n.States, "checked") && !slices.Contains(n.States, "disabled")
	}); err != nil {
		return err
	}
	c.check("antigravity_ide_history_survives_disable_and_restart", true,
		"关闭旧版 Antigravity IDE 来源并重启后，已保存的 1 个请求仍在汇总中；来源默认保持关闭，未自动重新授权。")
	return uiClose(s)
}

func waitLegacyIDESettings(ctx context.Context, path string, want bool) (settings.Settings, error) {
	var got settings.Settings
	err := uiEventually(ctx, 8*time.Second, "legacy IDE source switch reached disk", func() (bool, error) {
		var err error
		got, err = loadBusinessSettings(ctx, path)
		return err == nil && got.Sources.AntigravityIDE != nil && got.Sources.AntigravityIDE.Enabled == want, err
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
