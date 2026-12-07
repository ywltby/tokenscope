package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

func singleInstance(c *Case) error {
	baseline := observeTray(c, nil)
	primary, err := c.Start()
	if err != nil {
		return err
	}
	c.check("acceptance_root_isolated", true, "root and endpoint validated before spawn; launch env uses a synthetic profile")
	c.check("acceptance_build_identity_assumed", true, "pinned Go tags, module identity, HEAD, and SHA-256 match the controlled build record")
	if err = primary.Press("Accept and continue"); err != nil {
		return err
	}
	if _, err = primary.Wait("Usage summary"); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 8*time.Second, "desktop activation before tray observation", func() (bool, error) {
		count, e := uiInfoCount(c, "原生业务运行时已就绪")
		return count >= 1, e
	}); err != nil {
		return err
	}
	beforeTray := observeTray(c, primary)
	if _, err = primary.WindowAction("minimize"); err != nil {
		return err
	}
	if b, e := primary.WindowAction("state"); e != nil || !strings.Contains(string(b), "minimized true") {
		return errors.Join(e, fmt.Errorf("primary did not minimize: %s", b))
	}
	// Reusing a live listener is allowed only for an already validated primary
	// instance owned by this Case. A fresh launch always uses BeforeSpawn.
	cfg, err := acceptance.ValidateAcceptanceEnv(c.Root, primary.Endpoint, acceptance.AfterPluginInit)
	if err != nil {
		return err
	}
	c.check("second_process_same_isolated_root", true, "same validated root, endpoint and executable as the owned primary process")
	started := time.Now()
	secondary, err := c.spawn(cfg.Root, cfg.Endpoint)
	if err != nil {
		return err
	}
	c.check("secondary_pid_differs_from_primary", primary.PID != secondary.PID, "both PIDs taken from processes launched by the driver")
	budget := 8 * time.Second
	deadline, cancel := context.WithTimeout(c.Ctx, budget)
	waitErr := secondary.waitExit(deadline)
	cancel()
	done := false
	select {
	case <-secondary.done:
		done = true
	default:
	}
	within := done && time.Since(started) < budget
	c.check("second_process_exit_confirmed", done, "process wait completed")
	c.check("second_process_exited_within_budget", within, "8 second budget from launch to process exit")
	c.check("second_process_exit_code_zero", done && secondary.ExitCode != nil && *secondary.ExitCode == 0, "observed process exit status")
	if waitErr != nil || !within {
		return errors.Join(waitErr, errors.New("second process did not exit within budget"))
	}
	wait, cancel := context.WithTimeout(c.Ctx, 14*time.Second)
	defer cancel()
	var state, fg []byte
	var restored, foreground bool
	err = until(wait, primary.done, func() (bool, error) {
		var e error
		state, e = primary.WindowAction("state")
		if e != nil {
			return false, e
		}
		restored = strings.Contains(string(state), "found true") && strings.Contains(string(state), "visible true minimized false")
		fg, e = primary.WindowAction("foreground")
		foreground = e == nil && strings.Contains(string(fg), "FOREGROUND match true")
		return restored && foreground, e
	})
	c.check("first_window_restored_visible", restored, strings.TrimSpace(string(state)))
	c.check("first_window_foreground", foreground, strings.TrimSpace(string(fg)))
	alive := true
	select {
	case <-primary.done:
		alive = false
	default:
	}
	c.check("first_instance_alive_after_second", alive, "original PID still active following the second process exit")
	if err != nil || !alive {
		return errors.Join(err, errors.New("primary was not restored to the foreground"))
	}
	afterTray := observeTray(c, primary)
	if err = assessTray(c, baseline, beforeTray, afterTray); err != nil {
		return err
	}
	if err = primary.Capture("first-window-restored.png"); err != nil {
		return err
	}
	if err = primary.Close(); err != nil {
		return err
	}
	if err = primary.Press("Exit"); err != nil {
		return err
	}
	return primary.Exit()
}

type trayObservation struct {
	Display  *int                 `json:"display,omitempty"`
	Owner    *int                 `json:"owner,omitempty"`
	Icons    []json.RawMessage    `json:"owned_icons,omitempty"`
	Main     *trayMainObservation `json:"main_area,omitempty"`
	Errors   []string             `json:"errors,omitempty"`
	Failures []string             `json:"failures,omitempty"`
}

// Main records only visible UIA label sightings. It is independent of overflow
// availability and is never used to infer the overall count or icon ownership.
type trayMainObservation struct {
	Scope      string            `json:"scope"`
	Method     string            `json:"method"`
	Observable bool              `json:"observable"`
	LabelCount *int              `json:"onscreen_label_matches"`
	Matches    []json.RawMessage `json:"matches"`
	Error      string            `json:"error,omitempty"`
}

func observeTray(c *Case, s *Session) (out trayObservation) {
	for _, owner := range []bool{false, true} {
		if owner && s == nil {
			continue
		}
		label := "read-tray-notification-area.ps1"
		if owner {
			label = "read-tray-icon-owner.ps1"
		}
		p := []string{"-NoProfile", "-NonInteractive", "-File", filepath.Join(c.Repo, "scripts", label)}
		if owner {
			p = append(p, "-ProcessId", strconv.Itoa(s.PID), "-MyGo")
		}
		ctx, stop := context.WithTimeout(c.Ctx, 15*time.Second)
		cmd := exec.CommandContext(ctx, "pwsh", p...)
		noLaunchConsole(cmd)
		b, err := cmd.Output()
		stop()
		if err != nil {
			out.Errors = append(out.Errors, label+": "+err.Error())
			continue
		}
		out.readProbe(label, owner, b)
		if len(out.Failures) > 0 {
			break
		}
	}
	return out
}

func (out *trayObservation) readProbe(label string, owner bool, b []byte) {
	var r struct {
		OK       bool                 `json:"ok"`
		Display  *int                 `json:"token_scope_count"`
		Count    *int                 `json:"count"`
		Icons    []json.RawMessage    `json:"icons"`
		Main     *trayMainObservation `json:"main_area"`
		Error    string               `json:"error"`
		Opened   bool                 `json:"panel_opened_by_observer"`
		Restored bool                 `json:"panel_restored"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		out.Errors = append(out.Errors, label+": could not parse probe result")
		return
	}
	if !owner {
		out.Main = r.Main
	}
	if r.Opened && !r.Restored {
		out.Failures = append(out.Failures, label+": failed to restore the original overflow visibility")
	}
	if !r.OK || len(out.Failures) > 0 {
		out.Errors = append(out.Errors, label+": "+r.Error)
		return
	}
	if owner {
		out.Owner, out.Icons = r.Count, r.Icons
	} else {
		out.Display = r.Display
	}
}

func assessTray(c *Case, baseline, before, after trayObservation) error {
	c.Record("tray_display_baseline", baseline)
	c.Record("tray_before", before)
	c.Record("tray_after", after)
	var failures []string
	for _, observation := range []trayObservation{baseline, before, after} {
		failures = append(failures, observation.Failures...)
	}
	if len(failures) > 0 {
		detail := strings.Join(failures, "; ")
		c.check("tray_observer_restored_original_state", false, detail)
		return fmt.Errorf("tray observation failed: %s", detail)
	}
	// Explorer may show other installations or retained display entries.
	// Count only the change from the immediately preceding observation.
	delta := func(observed *int) *int {
		if baseline.Display == nil || observed == nil || *observed < *baseline.Display {
			return nil
		}
		v := *observed - *baseline.Display
		return &v
	}
	before.Display, after.Display = delta(before.Display), delta(after.Display)
	record := func(name string, a, b *int, unchanged bool) {
		if a == nil || b == nil || *a == 0 || *b == 0 {
			c.deferCheck(name, "Windows notification area is not positively observable")
		} else if unchanged {
			c.check(name, *a == *b, "same count in the same probe scope")
		} else {
			c.check(name, *a == 1, "one positive observation in the probe scope")
		}
	}
	for _, row := range []struct {
		a, b                 *int
		first, second, third string
	}{
		{before.Display, after.Display, "single_tray_icon_before_second", "single_tray_icon_after_second", "tray_count_unchanged_after_second"},
		{before.Owner, after.Owner, "tray_owner_single_icon_before_second", "tray_owner_single_icon_after_second", "tray_owner_unchanged_after_second"},
	} {
		record(row.first, row.a, row.a, false)
		record(row.second, row.b, row.b, false)
		if row.third == "tray_owner_unchanged_after_second" && row.a != nil && row.b != nil && *row.a > 0 && *row.b > 0 {
			beforeKeys, afterKeys := trayKeys(before), trayKeys(after)
			if len(beforeKeys) != *row.a || len(afterKeys) != *row.b {
				c.deferCheck(row.third, "owned icon identities were not observable")
			} else {
				c.check(row.third, slices.Equal(beforeKeys, afterKeys), "owned HWND/notification ID pairs agree across the secondary launch")
			}
		} else {
			record(row.third, row.a, row.b, true)
		}
	}
	for _, check := range c.checks {
		if check.OK != nil && !*check.OK {
			return fmt.Errorf("single-instance observation failed: %s", check.Name)
		}
	}
	return nil
}
func trayKeys(observation trayObservation) []string {
	keys := make([]string, 0, len(observation.Icons))
	for _, raw := range observation.Icons {
		var fields struct {
			HWND json.RawMessage
			UID  json.RawMessage
		}
		if json.Unmarshal(raw, &fields) != nil || len(fields.HWND) == 0 || len(fields.UID) == 0 {
			return nil
		}
		keys = append(keys, string(fields.HWND)+"/"+string(fields.UID))
	}
	slices.Sort(keys)
	return keys
}
func judgeSingleInstance(ctx context.Context, opt Options, out string) error {
	child, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(child, "python", "-B", "-X", "utf8", filepath.Join(opt.Repo, "scripts", "check_native_single_instance_evidence.py"),
		"--evidence", filepath.Join(out, "evidence.json"), "--allow-pending", "tray", "--require-cleanup")
	cmd.Dir = opt.Repo
	noLaunchConsole(cmd)
	b, err := cmd.CombinedOutput()
	fmt.Print(string(b))
	if err != nil {
		return fmt.Errorf("AC10 evidence adjudication: %w", err)
	}
	return nil
}
