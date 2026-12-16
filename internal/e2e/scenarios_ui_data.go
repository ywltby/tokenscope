package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

func uiInfoCount(c *Case, contains string) (int, error) {
	paths, err := filepath.Glob(filepath.Join(c.Data, "logs", "tokenscope.log.*"))
	if err != nil {
		return 0, err
	}
	total := 0
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(line, "level=INFO") && strings.Contains(line, contains) {
				total++
			}
		}
	}
	return total, nil
}

func uiRefresh(c *Case) error {
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	events := uiDefaultClaude(c)
	if err := uiClaudeEvent(events, "refresh", "initial", time.Now().Add(-time.Minute)); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 12*time.Second); err != nil {
		return err
	}
	if err = uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if err = uiSelect(s, "Automatic read interval", "5s"); err != nil {
		return err
	}
	if err = s.Press("General"); err != nil {
		return err
	}
	if err = uiSelect(s, "Reporting time zone", "Asia/Shanghai"); err != nil {
		return err
	}
	readPrefs := func() (bool, error) {
		pref, err := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
		return err == nil && pref.CollectIntervalSecs != nil && *pref.CollectIntervalSecs == 5 &&
			pref.Timezone != nil && *pref.Timezone == "Asia/Shanghai", err
	}
	if err = uiEventually(c.Ctx, 5*time.Second, "interval and reporting time zone reached disk", readPrefs); err != nil {
		return err
	}
	if err = s.Press("Summary"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 8*time.Second); err != nil {
		return err
	}
	at := time.Now()
	if err = uiClaudeEvent(events, "refresh", "scheduled", at.Add(-time.Second)); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 2, 14*time.Second); err != nil {
		return err
	}
	latency := time.Since(at)
	if err = uiEventually(c.Ctx, 5*time.Second, "usage-changing collection logged", func() (bool, error) {
		n, err := uiInfoCount(c, "历史库采集")
		return n >= 2, err
	}); err != nil {
		return err
	}
	infoBefore, err := uiInfoCount(c, "")
	if err != nil {
		return err
	}
	idleStart := time.Now()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-c.Ctx.Done():
		return c.Ctx.Err()
	case <-timer.C:
	}
	idleDuration := time.Since(idleStart)
	after, err := uiInfoCount(c, "")
	if err != nil {
		return err
	}
	if after != infoBefore {
		return fmt.Errorf("INFO lines increased without new usage over 30 real seconds: %d → %d", infoBefore, after)
	}
	if err = uiWaitRequests(s, 2, 3*time.Second); err != nil {
		return err
	}
	if err = s.Capture("refresh-idle.png"); err != nil {
		return err
	}
	if err = uiClose(s); err != nil {
		return err
	}
	s, err = c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 2, 12*time.Second); err != nil {
		return err
	}
	n, err := uiWaitNode(s, "restored five-second read interval", func(n Node) bool {
		return n.Role == "status" && strings.Contains(n.Description, "Reads every 5 seconds")
	})
	if err != nil {
		return err
	}
	if ok, err := readPrefs(); err != nil || !ok {
		return fmt.Errorf("interval or reporting time zone lost across restart: saved=%t, error=%v", ok, err)
	}
	c.Record("automatic_ingest_ms", latency.Milliseconds())
	c.Record("idle_observation_ms", idleDuration.Milliseconds())
	c.Record("idle_info_lines_before_and_after", []int{infoBefore, after})
	c.Record("restart_read_interval", n.Description)
	if err = uiClose(s); err != nil {
		return err
	}
	if err = c.Subcase("usage-data-refresh", uiRefreshUsageData); err != nil {
		return err
	}
	return c.Subcase("rolling-boundary", uiRefreshClock)
}

func uiRefreshUsageData(c *Case) error {
	if err := uiSeed(c, func(p *settings.Settings) { p.CollectIntervalSecs = uiPtr(uint32(60)) }); err != nil {
		return err
	}
	if err := uiSeedZCodeNoticeLedger(c, privacyZCodePath(c), "manual", 6); err != nil {
		return err
	}
	start := time.Now()
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 6, 12*time.Second); err != nil {
		return err
	}
	if err = uiSettingsSection(s, "Usage data"); err != nil {
		return err
	}
	waitCounters := func(files, requests string) error {
		return uiEventually(c.Ctx, 10*time.Second, "Usage data shows "+files+" files and "+requests+" requests", func() (bool, error) {
			nodes, err := s.Tree()
			if err != nil {
				return false, err
			}
			matches := func(label, value string) bool {
				key, ok := uiNamedRole(nodes, label, "text")
				if !ok {
					return false
				}
				_, cy := key.Bounds.Center()
				_, ok = uiFind(nodes, func(n Node) bool {
					_, y := n.Bounds.Center()
					return n.Role == "text" && n.Label == value && n.Bounds.X > key.Bounds.X && y >= cy-3 && y <= cy+3
				})
				return ok
			}
			return matches("Collected files", files) && matches("Saved requests", requests), nil
		})
	}
	if err = waitCounters("1", "6"); err != nil {
		return err
	}
	if err = seedPrivacyCodeBuddy(c); err != nil {
		return err
	}
	if err = s.Press("Refresh"); err != nil {
		return err
	}
	if err = waitCounters("2", "7"); err != nil {
		return err
	}
	elapsed := time.Since(start)
	if elapsed >= time.Minute {
		return fmt.Errorf("usage data counters were not verified before first timer tick: %v", elapsed)
	}
	c.Record("manual_settings_collection_ms_since_launch", elapsed.Milliseconds())
	if err = s.Capture("settings-manual-2-files-7-requests"); err != nil {
		return err
	}
	if err = s.Press("Summary"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 7, 10*time.Second); err != nil {
		return err
	}
	c.check("usage_data_refresh_collects_while_summary_hidden", true, "Usage data changed from 1 file and 6 requests to 2 files and 7 requests before the first timer tick. Summary also showed 7.")
	return uiClose(s)
}

func uiRefreshClock(c *Case) error {
	if err := uiSeed(c, func(p *settings.Settings) {
		// Isolate the real clock tick from automatic source polling.
		p.CollectIntervalSecs = uiPtr(uint32(60))
		p.UI.ViewFilters = &settings.ViewFilters{Preset: &settings.RangePreset{Kind: "rolling", Hours: 24}}
	}); err != nil {
		return err
	}
	now := time.Now()
	events := uiDefaultClaude(c)
	for _, sample := range []struct {
		id string
		at time.Time
	}{
		{"stable", now.Add(-time.Minute)}, {"rolling-edge", now.Add(-24*time.Hour + 19*time.Second)},
	} {
		if err := uiClaudeEvent(events, "clock", sample.id, sample.at); err != nil {
			return err
		}
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 2, 12*time.Second); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 42*time.Second); err != nil {
		return err
	}
	if err = s.Capture("rolling-boundary.png"); err != nil {
		return err
	}
	// All time must still include both records. No input reached the app
	// during the rolling observation, and no source sample was modified.
	trigger, err := uiWaitNode(s, "rolling date trigger", func(n Node) bool {
		return n.Supports("press") && (strings.Contains(n.Label, "24 hours") || n.Label == "24h")
	})
	if err != nil {
		return err
	}
	if err = s.Client.Act(c.Ctx, s.Window, trigger.ID, "press", nil); err != nil {
		return err
	}
	if err = s.Press("All time"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 2, 10*time.Second); err != nil {
		return err
	}
	c.Prove("ui_refresh_clock", "真实时钟向前推进，滚动 24h 的 Requests 从 2 变 1。切到全部时间后重新显示 2，排除历史删除与新增输入触发。")
	c.Record("boundary_event_utc", now.Add(-24*time.Hour+19*time.Second).UTC())
	return uiClose(s)
}

func uiCollectionStatus(c *Case) error {
	if err := uiSeed(c, func(p *settings.Settings) { p.CollectIntervalSecs = uiPtr(uint32(5)) }); err != nil {
		return err
	}
	events := uiDefaultClaude(c)
	if err := uiClaudeEvent(events, "collection", "initial", time.Now().Add(-time.Minute)); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 12*time.Second); err != nil {
		return err
	}
	// Align to a quiet collection cycle to sample the next real one from
	// start to end. There is no synthetic status/backend override.
	var first time.Time
	visible := time.Duration(0)
	readSeen := 0
	err = uiEventually(c.Ctx, 18*time.Second, "observe complete visible real Reading cycle", func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		status, ok := uiVisibleStatus(nodes)
		if !ok {
			return false, nil
		}
		if status.Label == "Reading" {
			readSeen++
			if first.IsZero() {
				first = time.Now()
			}
		} else if !first.IsZero() {
			visible = time.Since(first)
			if uiFullReadDuration(visible, uiPoll) {
				if status.Label != "Updated" {
					return false, fmt.Errorf("Reading did not settle to Updated: %q", status.Label)
				}
				return true, nil
			}
			// The initial sample may have landed in the middle of a
			// previous cycle; test the next complete cycle instead.
			first = time.Time{}
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("%w (visible=%s, samples=%d)", err, visible, readSeen)
	}
	before, err := uiInfoCount(c, "历史库采集")
	if err != nil {
		return err
	}
	if _, err = s.WindowAction("minimize"); err != nil {
		return err
	}
	state, err := s.WindowAction("state")
	if err != nil || !strings.Contains(string(state), "minimized true") {
		return fmt.Errorf("owned window did not enter real iconic state: %s (%v)", state, err)
	}
	if err = uiClaudeEvent(events, "collection", "while-minimized", time.Now().Add(-time.Second)); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 14*time.Second, "observe usage-changing INFO while window is minimized", func() (bool, error) {
		count, err := uiInfoCount(c, "历史库采集")
		return count > before, err
	}); err != nil {
		return err
	}
	state, err = s.WindowAction("state")
	if err != nil || !strings.Contains(string(state), "minimized true") {
		return fmt.Errorf("owned window restored before hidden ingestion proof: %s (%v)", state, err)
	}
	if _, err = s.WindowAction("restore"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 2, 12*time.Second); err != nil {
		return err
	}
	if err = s.Press("Refresh"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 2, 12*time.Second); err != nil {
		return err
	}
	if err = s.Capture("collection-restored.png"); err != nil {
		return err
	}
	c.Record("reading_visible_ms", visible.Milliseconds())
	c.Record("reading_samples", readSeen)
	c.Record("win32_hidden_ingest", strings.TrimSpace(string(state)))
	c.Prove("ui_refresh_lifecycle", "原生 Reading 完整可见约 1 秒后回到 Updated。Win32 最小化期间新增采集已写 INFO，恢复时 Requests 从 1 到 2，手动刷新不产生重复。")
	if err = uiClose(s); err != nil {
		return err
	}
	return c.Subcase("database-write-contention", uiCollectionFailure)
}

// Exercise slow and failed collection with real database contention. No
// application test seam changes its status or replaces its repository.
func uiCollectionFailure(c *Case) error {
	if err := uiSeed(c, func(p *settings.Settings) { p.CollectIntervalSecs = uiPtr(uint32(5)) }); err != nil {
		return err
	}
	events := uiDefaultClaude(c)
	if err := uiClaudeEvent(events, "blocked", "initial", time.Now().Add(-time.Minute)); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 12*time.Second); err != nil {
		return err
	}
	conn, err := sqlite3.OpenFlags(filepath.Join(c.Data, "history.db"), sqlite3.OPEN_READWRITE)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err = conn.BusyTimeout(2 * time.Second); err != nil {
		return err
	}
	tx, err := conn.BeginImmediate()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = uiClaudeEvent(events, "blocked", "waiting-for-recovery", time.Now().Add(-time.Second)); err != nil {
		return err
	}
	var reading time.Time
	var failure time.Duration
	var last string
	err = uiEventually(c.Ctx, 32*time.Second, "live collection blocked by SQLite and then reported failed", func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		if n, ok := uiVisibleStatus(nodes); ok {
			last = n.Label
			if n.Label == "Reading" && reading.IsZero() {
				reading = time.Now()
			}
			if n.Label == "Read failed" && !reading.IsZero() {
				failure = time.Since(reading)
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("%w (last status %q)", err, last)
	}
	if failure < 2*time.Second {
		return fmt.Errorf("real slow blocked collection status ended too early: %s", failure)
	}
	if err = uiWaitRequests(s, 1, 4*time.Second); err != nil {
		return err
	}
	if err = s.Capture("collection-sqlite-failed.png"); err != nil {
		return err
	}
	if err = tx.Rollback(); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 2, 18*time.Second); err != nil {
		return err
	}
	if _, err = uiWaitNode(s, "updated after actual lock release", func(n Node) bool {
		return n.Label == "Updated" && n.Role == "status"
	}); err != nil {
		return err
	}
	if err = s.Capture("collection-sqlite-recovered.png"); err != nil {
		return err
	}
	c.Record("real_sqlite_contention_reading_until_failure_ms", failure.Milliseconds())
	c.Record("retained_and_recovered_request_count", []int{1, 2})
	return uiClose(s)
}
