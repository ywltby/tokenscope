package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

const (
	privacyGateLabel    = "Privacy Policy"
	privacyTermsLabel   = "License Agreement"
	privacyAcceptLabel  = "Accept and continue"
	privacyDeclineLabel = "Decline and exit"
	privacyExitDialog   = "Exit TokenScope?"
	privacySummary      = "Usage summary"
)

func privacyScenarios() map[string]scenarioFunc {
	registered := map[string]scenarioFunc{
		"privacy-preseeded":          privacyPreseeded,
		"privacy-denied-business":    privacyDeniedBusiness,
		"privacy-accept-order":       privacyAcceptOrder,
		"privacy-variants-corrupt":   privacyCorrupt,
		"privacy-variants-close":     privacyClose,
		"privacy-revision6-consent":  privacyRevisionSix,
		"privacy-revision11-consent": func(c *Case) error { return privacyReconsent(c, 11, "") },
		"privacy-revision12-consent": func(c *Case) error { return privacyReconsent(c, 12, "") },
		"privacy-revision13-consent": func(c *Case) error { return privacyReconsent(c, 13, "") },
		"privacy-revision10-consent": func(c *Case) error { return privacyReconsent(c, 10, "") },
		"privacy-revision9-consent":  func(c *Case) error { return privacyReconsent(c, 9, "") },
		"privacy-revision8-consent":  func(c *Case) error { return privacyReconsent(c, 8, "") },
		"privacy-revision7-consent":  func(c *Case) error { return privacyReconsent(c, 7, "") },
	}
	for revision := 2; revision <= 5; revision++ {
		rev := revision
		registered[fmt.Sprintf("privacy-revision%d-consent", rev)] = func(c *Case) error {
			return privacyReconsent(c, rev, "")
		}
	}
	return registered
}

func privacyGate(s *Session) error {
	for _, label := range []string{privacyGateLabel, privacyAcceptLabel, privacyDeclineLabel, "The Simplified Chinese legal text is authoritative.", "TokenScope 隐私政策"} {
		if _, err := s.Wait(label); err != nil {
			return err
		}
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	legal := false
	allowed := []string{privacyGateLabel, privacyTermsLabel, privacyAcceptLabel, privacyDeclineLabel, "Check again"}
	for _, n := range nodes {
		legal = legal || n.Role == "dialog" && n.Label == privacyGateLabel
		if n.WebView || n.Label == privacySummary || n.Label == "Main navigation" || n.Label == "Settings" || n.Role == "table" {
			return fmt.Errorf("native privacy window exposed business node %q (%s)", n.Label, n.Role)
		}
		for _, action := range n.Actions {
			switch action {
			case "focus", "scrollIntoView":
				// Reading and navigating offline legal text is allowed.
			case "press":
				if !slices.Contains(allowed, n.Label) {
					return fmt.Errorf("unexpected press capability before consent: %q (%s)", n.Label, n.Role)
				}
			default:
				return fmt.Errorf("unexpected %s capability before consent: %q (%s)", action, n.Label, n.Role)
			}
		}
	}
	if !legal {
		return errors.New("native privacy consent dialog is missing")
	}
	return nil
}

func privacyCheckLegalTabs(s *Session) error {
	if err := s.Press(privacyTermsLabel); err != nil {
		return err
	}
	if _, err := s.Wait("TokenScope 最终用户许可与免责协议"); err != nil {
		return err
	}
	if _, err := s.Wait("The Simplified Chinese legal text is authoritative."); err != nil {
		return err
	}
	return s.Press(privacyGateLabel)
}

func privacyRequireNativeOnly(s *Session) error {
	// A benign script used only to probe the published upstream protocol.
	// The native window must not expose the WebView/IPC execution surface.
	err := s.Client.request(s.Case.Ctx, "eval", map[string]any{"window": s.Window, "script": "true"}, nil)
	var protocolErr *ProtocolError
	if !errors.As(err, &protocolErr) || protocolErr.Code != "unsupported" {
		return fmt.Errorf("expected the native window to refuse WebView eval, got %v", err)
	}
	return nil
}

func privacyKnownBlocked(c *Case, before map[string]privacyFileMark, n *privacyNetwork) error {
	after, err := privacySnapshot(c)
	if err != nil {
		return err
	}
	if changes := privacyChanged(before, after); len(changes) != 0 {
		return fmt.Errorf("business/profile files changed before consent: %v", changes)
	}
	trace, err := readPrivacyTrace(c)
	if err != nil {
		return err
	}
	if len(trace) != 0 {
		return fmt.Errorf("unexpected trace event before consent: %s (seq=%d)", trace[0].Event, trace[0].Seq)
	}
	if prices, proxy := n.priceHits.Load(), n.proxyHits.Load(); prices != 0 || proxy != 0 {
		return fmt.Errorf("network was reached before consent: pricing=%d proxy=%d", prices, proxy)
	}
	return nil
}

func privacyDecline(s *Session, cancelOnce bool) error {
	if err := s.Press(privacyDeclineLabel); err != nil {
		return err
	}
	if _, err := s.Wait(privacyExitDialog); err != nil {
		return err
	}
	if cancelOnce {
		if err := s.Press("Cancel"); err != nil {
			return err
		}
		if err := s.WaitGone(privacyExitDialog); err != nil {
			return err
		}
		if err := privacyGate(s); err != nil {
			return err
		}
		if err := s.Press(privacyDeclineLabel); err != nil {
			return err
		}
		if _, err := s.Wait(privacyExitDialog); err != nil {
			return err
		}
	}
	if err := s.Press("Exit"); err != nil {
		return err
	}
	return s.Exit()
}

func privacyPreseeded(c *Case) error {
	if err := privacyWrite(filepath.Join(c.Data, "settings.toml"), privacyConsentFixture(1, "")); err != nil {
		return err
	}
	if err := seedPrivacyBusiness(c, true); err != nil {
		return err
	}
	if err := seedPrivacyClaude(c); err != nil {
		return err
	}
	if err := writePrivacyLevelDB(privacyLegacyDB(filepath.Join(c.Root, "webview")), privacyIsolatedPreferences); err != nil {
		return err
	}
	if err := writePrivacyLevelDB(privacyLegacyDB(privacyHostWebView(c.LocalAppData)), privacyHostPreferences); err != nil {
		return err
	}
	before, err := privacySnapshot(c)
	if err != nil {
		return err
	}
	net := newPrivacyNetwork()
	defer net.close()
	s, err := c.Start(net.env())
	if err != nil {
		return err
	}
	if err := privacyGate(s); err != nil {
		return err
	}
	if err := privacyCheckLegalTabs(s); err != nil {
		return err
	}
	started := time.Now()
	if err := privacyDelay(c.Ctx, 15*time.Second); err != nil {
		return err
	}
	duration := time.Since(started)
	c.Record("preseeded_observation_ms", duration.Milliseconds())
	if err := privacyGate(s); err != nil {
		return err
	}
	if err := privacyKnownBlocked(c, before, net); err != nil {
		return err
	}
	if err := s.Capture("privacy-preseeded-observed.png"); err != nil {
		return err
	}
	if err := privacyDecline(s, true); err != nil {
		return err
	}
	if err := privacyKnownBlocked(c, before, net); err != nil {
		return err
	}
	c.Record("preseeded_unchanged_files_and_directories", len(before))
	c.Prove("privacy_no_business_effects_before_acceptance",
		fmt.Sprintf("revision 1 real window observed for %d ms; business UI absent; %d prelaunch filesystem entries (including SQLite WAL/SHM and both legacy profiles), trace, pricing and proxy untouched through denial and clean exit", duration.Milliseconds(), len(before)))
	return nil
}

func privacyDeniedBusiness(c *Case) error {
	if err := seedPrivacyClaude(c); err != nil {
		return err
	}
	if err := writePrivacyLevelDB(privacyLegacyDB(filepath.Join(c.Root, "webview")), privacyIsolatedPreferences); err != nil {
		return err
	}
	if err := writePrivacyLevelDB(privacyLegacyDB(privacyHostWebView(c.LocalAppData)), privacyHostPreferences); err != nil {
		return err
	}
	before, err := privacySnapshot(c)
	if err != nil {
		return err
	}
	registry, err := privacyRegistrySnapshot()
	if err != nil {
		return err
	}
	net := newPrivacyNetwork()
	defer net.close()
	s, err := c.Start(net.env())
	if err != nil {
		return err
	}
	if err := privacyGate(s); err != nil {
		return err
	}
	if err := privacyRequireNativeOnly(s); err != nil {
		return err
	}
	// Exercise keyboard navigation and the legal tabs through the original
	// native protocol; no bridge or hidden route exposes business actions.
	if err := s.Key("Tab"); err != nil {
		return err
	}
	if err := privacyCheckLegalTabs(s); err != nil {
		return err
	}
	if err := privacyGate(s); err != nil {
		return err
	}
	if err := privacyKnownBlocked(c, before, net); err != nil {
		return err
	}
	if err := s.Capture("privacy-denied-business.png"); err != nil {
		return err
	}
	if err := privacyDecline(s, true); err != nil {
		return err
	}
	if err := privacyKnownBlocked(c, before, net); err != nil {
		return err
	}
	afterReg, err := privacyRegistrySnapshot()
	if err != nil {
		return err
	}
	if registry != afterReg {
		return errors.New("TokenScope Windows startup registry values changed during denial")
	}
	c.Record("denied_runtime_checks", map[string]any{"native_only": true, "business_nodes": 0, "business_events": 0,
		"pricing_hits": net.priceHits.Load(), "proxy_hits": net.proxyHits.Load(), "legacy_profiles_unchanged": true, "registry_unchanged": true})
	c.Prove("privacy_denied_ipc_has_no_filesystem_or_network_effect",
		"no WebView/IPC or actionable business nodes in the native tree before consent; legal-only interactions and decline leave zero business trace, pricing/proxy hits, filesystem changes or Run/StartupApproved registry changes")
	return nil
}

func privacyAcceptOrder(c *Case) error {
	path := filepath.Join(c.Data, "settings.toml")
	if err := privacyWrite(path, privacyConsentFixture(0, "quit")); err != nil {
		return err
	}
	if err := seedPrivacyClaude(c); err != nil {
		return err
	}
	before, err := privacySnapshot(c)
	if err != nil {
		return err
	}
	net := newPrivacyNetwork()
	defer net.close()
	s, err := c.Start(net.env())
	if err != nil {
		return err
	}
	if err := privacyGate(s); err != nil {
		return err
	}
	if err := privacyKnownBlocked(c, before, net); err != nil {
		return err
	}
	n, err := s.Wait(privacyAcceptLabel)
	if err != nil {
		return err
	}
	x, y := n.Bounds.Center()
	if n.Bounds.Width <= 0 || n.Bounds.Height <= 0 {
		return errors.New("consent button has no visible hit area")
	}
	// Deliver both native clicks in one input request, before any driver
	// wait can accidentally serialize the two attempts into separate tests.
	if err := s.Client.Input(c.Ctx, s.Window,
		InputEvent{Type: "click", X: x, Y: y, ClickCount: 2},
	); err != nil {
		return err
	}
	if err := privacyWaitBusiness(c, s); err != nil {
		return err
	}
	if err := s.Capture("privacy-accept-order.png"); err != nil {
		return err
	}
	if err := privacyExitReady(s); err != nil {
		return err
	}
	rows, err := readPrivacyTrace(c)
	if err != nil {
		return err
	}
	if err := verifyPrivacyTraceOrder(rows, path, false); err != nil {
		return err
	}
	if err := privacyCurrentSettings(c, path); err != nil {
		return err
	}
	c.Record("double_press_trace", rows)
	return privacyRestart(c, net, len(rows), "privacy-accept-restart.png", nil)
}

func privacyCorrupt(c *Case) error {
	path := filepath.Join(c.Data, "settings.toml")
	if err := privacyWrite(path, []byte("privacy_policy_accepted = true\n[invalid\n")); err != nil {
		return err
	}
	before, err := privacySnapshot(c)
	if err != nil {
		return err
	}
	net := newPrivacyNetwork()
	defer net.close()
	s, err := c.Start(net.env())
	if err != nil {
		return err
	}
	if err := privacyGate(s); err != nil {
		return err
	}
	for _, label := range []string{"Could not check privacy settings or start the main view.", "Check again"} {
		if _, err := s.Wait(label); err != nil {
			return err
		}
	}
	if err := s.Press("Check again"); err != nil {
		return err
	}
	if _, err := s.Wait("Could not check privacy settings or start the main view."); err != nil {
		return err
	}
	if err := s.Capture("privacy-corrupt-blocked.png"); err != nil {
		return err
	}
	if err := privacyDecline(s, false); err != nil {
		return err
	}
	if err := privacyKnownBlocked(c, before, net); err != nil {
		return err
	}
	return c.Subcase("boot-stall", privacyBootStall)
}

func privacyBootStall(c *Case) error {
	path := filepath.Join(c.Data, "settings.toml")
	if err := privacyWrite(path, privacyConsentFixture(int(settings.PrivacyPolicyRevision), "quit")); err != nil {
		return err
	}
	if err := seedPrivacyClaude(c); err != nil {
		return err
	}
	before, err := privacySnapshot(c)
	if err != nil {
		return err
	}
	net := newPrivacyNetwork()
	defer net.close()
	s, err := c.Start(net.env(), map[string]string{"TOKENSCOPE_ACCEPTANCE_BOOT_STALL": "1"})
	if err != nil {
		return err
	}
	if _, err := s.Wait("Checking privacy settings…"); err != nil {
		return err
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		seen, err := s.Has("The privacy check is taking longer than expected. You can check again.")
		if err != nil {
			return err
		}
		if seen {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("native boot check never exposed a recovery notice")
		}
		if err := privacyDelay(c.Ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	if err := privacyKnownBlocked(c, before, net); err != nil {
		return err
	}
	if err := s.Capture("privacy-boot-stall-retry.png"); err != nil {
		return err
	}
	if err := s.Press("Check again"); err != nil {
		return err
	}
	if err := privacyWaitBusiness(c, s); err != nil {
		return err
	}
	if err := s.Capture("privacy-boot-stall-recovered.png"); err != nil {
		return err
	}
	if err := privacyExitReady(s); err != nil {
		return err
	}
	rows, err := readPrivacyTrace(c)
	if err != nil {
		return err
	}
	if err := verifyPrivacyTraceOrder(rows, path, true); err != nil {
		return err
	}
	c.Prove("boot_stall_recovery", "original native window shows the real timeout and Check again; retry of an unchanged current-consent file reaches the summary with one initialization and no consent rewrite")
	return nil
}

func privacyClose(c *Case) error {
	if err := privacyRememberedClose(c, "minimize"); err != nil {
		return err
	}
	return c.Subcase("remembered-quit", func(child *Case) error { return privacyRememberedClose(child, "quit") })
}

func privacyRememberedClose(c *Case, action string) error {
	if err := privacyWrite(filepath.Join(c.Data, "settings.toml"), privacyConsentFixture(0, action)); err != nil {
		return err
	}
	before, err := privacySnapshot(c)
	if err != nil {
		return err
	}
	net := newPrivacyNetwork()
	defer net.close()
	s, err := c.Start(net.env())
	if err != nil {
		return err
	}
	if err := privacyGate(s); err != nil {
		return err
	}
	if err := s.Close(); err != nil {
		return err
	}
	if _, err := s.Wait(privacyExitDialog); err != nil {
		return err
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if strings.Contains(n.Label, "Remember this choice") || n.Label == "Minimize to tray" {
			return fmt.Errorf("remembered business close action was exposed before consent: %s", n.Label)
		}
	}
	if err := s.Press("Cancel"); err != nil {
		return err
	}
	if err := s.WaitGone(privacyExitDialog); err != nil {
		return err
	}
	if err := privacyGate(s); err != nil {
		return err
	}
	if err := s.Close(); err != nil {
		return err
	}
	if _, err := s.Wait(privacyExitDialog); err != nil {
		return err
	}
	if err := s.Capture("privacy-window-close-" + action + ".png"); err != nil {
		return err
	}
	if err := s.Press("Exit"); err != nil {
		return err
	}
	if err := s.Exit(); err != nil {
		return err
	}
	if err := privacyKnownBlocked(c, before, net); err != nil {
		return err
	}
	c.Record("quarantined_WM_CLOSE", map[string]any{"remembered": action, "cancel_kept_window": true, "normal_exit": true, "no_window_state_write": true})
	return nil
}

func privacyWaitBusiness(c *Case, s *Session) error {
	if _, err := s.Wait(privacySummary); err != nil {
		return err
	}
	if err := s.WaitGone(privacyAcceptLabel); err != nil {
		return err
	}
	deadline := time.Now().Add(12 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		rows, err := readPrivacyTrace(c)
		if err == nil && slices.ContainsFunc(rows, func(r privacyTraceEntry) bool { return r.Event == "source_file_read" }) {
			return nil
		}
		lastErr = err
		if err := privacyDelay(c.Ctx, 50*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("no synthetic collection was observed in the real window: %v", lastErr)
}

func privacyCurrentSettings(c *Case, path string) error {
	raw, err := readFixtureFile(c.Ctx, path)
	if err != nil {
		return err
	}
	return verifyPrivacyConsentBytes(raw, int(settings.PrivacyPolicyRevision))
}

func privacyExitReady(s *Session) error {
	// Every accepting fixture explicitly preloads close_action=quit. The
	// same real WM_CLOSE is ignored until the Gate reaches Ready.
	if err := s.Close(); err != nil {
		return err
	}
	return s.Exit()
}

func privacyRestart(c *Case, n *privacyNetwork, priorEvents int, shot string, check func(*Session) error) error {
	s, err := c.Start(n.env())
	if err != nil {
		return err
	}
	if _, err := s.Wait(privacySummary); err != nil {
		return err
	}
	if has, err := s.Has(privacyAcceptLabel); err != nil || has {
		return fmt.Errorf("restarted current-consent app presented the gate: %t (%v)", has, err)
	}
	if check != nil {
		if err := check(s); err != nil {
			return err
		}
	}
	if err := s.Capture(shot); err != nil {
		return err
	}
	if err := privacyExitReady(s); err != nil {
		return err
	}
	rows, err := readPrivacyTrace(c)
	if err != nil {
		return err
	}
	if err := verifyPrivacyRestartTrace(rows, priorEvents); err != nil {
		return err
	}
	c.Record("authorized_restart", map[string]any{"pid": s.PID, "privacy_prompt": false, "new_initializations": 1, "legacy_preferences_reopened": false})
	return nil
}

func privacyRevisionSix(c *Case) error {
	if err := privacyReconsent(c, 6, "both"); err != nil {
		return err
	}
	for _, shape := range []string{"missing", "junction"} {
		if err := c.Subcase(shape, func(child *Case) error { return privacyReconsent(child, 6, shape) }); err != nil {
			return err
		}
	}
	return nil
}

func privacyReconsent(c *Case, revision int, shape string) error {
	path := filepath.Join(c.Data, "settings.toml")
	old := privacyConsentFixture(revision, "quit")
	if err := verifyPrivacyConsentBytes(old, revision); err != nil {
		return err
	}
	if err := privacyWrite(path, old); err != nil {
		return err
	}
	if err := seedPrivacyBusiness(c, false); err != nil {
		return err
	}
	if err := seedPrivacyClaude(c); err != nil {
		return err
	}
	if revision >= 11 && revision <= 13 {
		if err := seedPrivacyOpenCode(c); err != nil {
			return err
		}
		if err := seedPrivacyQoder(c); err != nil {
			return err
		}
	}
	if revision == 9 {
		if err := seedPrivacyMiMo(c); err != nil {
			return err
		}
	}
	if revision == 8 {
		if err := seedPrivacyDSH(c); err != nil {
			return err
		}
	}
	zcode := revision == 7
	if zcode {
		if err := seedPrivacyZCode(c); err != nil {
			return err
		}
	}
	projected := revision == 4
	if revision == 7 {
		if err := seedPrivacyCodeBuddy(c); err != nil {
			return err
		}
	}
	if projected {
		if _, err := seedPrivacyAntigravity(c); err != nil {
			return err
		}
	}
	host := privacyHostWebView(c.LocalAppData)
	isolated := filepath.Join(c.Root, "webview")
	hostPaths := []string{host, privacyHostWebView(filepath.Join(c.Root, "framework"))}
	if shape != "" {
		// The application remaps LOCALAPPDATA into the acceptance renderer
		// sandbox. Challenge a fallback through either the input profile or
		// the effective environment, without writing to the actual host.
		for _, p := range hostPaths {
			if err := writePrivacyLevelDB(privacyLegacyDB(p), privacyHostPreferences); err != nil {
				return err
			}
		}
		if shape == "both" {
			if err := writePrivacyLevelDB(privacyLegacyDB(isolated), privacyIsolatedPreferences); err != nil {
				return err
			}
		}
	}
	readOnly := map[string]map[string]privacyFileMark{}
	readOnlyPaths := []string{filepath.Join(c.Root, "sources")}
	if shape != "" {
		readOnlyPaths = append(readOnlyPaths, hostPaths...)
		if shape != "junction" {
			readOnlyPaths = append(readOnlyPaths, isolated)
		}
	}
	for _, p := range readOnlyPaths {
		items, err := privacyFingerprint(p)
		if err != nil {
			return err
		}
		readOnly[p] = items
	}
	keepFixtures := func() error {
		for p, before := range readOnly {
			if err := privacySameFiles(p, before); err != nil {
				return err
			}
		}
		return nil
	}
	before, err := privacySnapshot(c)
	if err != nil {
		return err
	}
	net := newPrivacyNetwork()
	defer net.close()
	s, err := c.Start(net.env())
	if err != nil {
		return err
	}
	if err := privacyGate(s); err != nil {
		return err
	}
	if err := privacyKnownBlocked(c, before, net); err != nil {
		return err
	}
	found, err := readFixtureFile(c.Ctx, path)
	if err != nil {
		return err
	}
	if !bytes.Equal(found, old) {
		return fmt.Errorf("revision %d settings were rewritten before consent", revision)
	}
	if revision >= 4 {
		if err := privacyRequireNativeOnly(s); err != nil {
			return err
		}
		// Refusal must persist across exit and fresh startup, leaving the
		// old settings and every preseeded business/profile path unchanged.
		if err := privacyDecline(s, false); err != nil {
			return err
		}
		if err := privacyKnownBlocked(c, before, net); err != nil {
			return err
		}
		s, err = c.Start(net.env())
		if err != nil {
			return err
		}
		if err := privacyGate(s); err != nil {
			return err
		}
		if err := privacyKnownBlocked(c, before, net); err != nil {
			return err
		}
		c.Record("revision_denial_survives_restart", true)
	}
	if shape == "junction" {
		// Inserting the synthetic link after startup witnesses the
		// migration guard independently of the spawn preflight.
		if err := privacyMakeJunction(c, isolated, host); err != nil {
			return err
		}
	}
	if err := s.Capture(fmt.Sprintf("privacy-revision%d-quarantined.png", revision)); err != nil {
		return err
	}
	if err := s.Press(privacyAcceptLabel); err != nil {
		return err
	}
	if err := privacyWaitBusiness(c, s); err != nil {
		return err
	}
	if revision >= 11 && revision <= 13 {
		if err := checkRevision12Sources(s); err != nil {
			return err
		}
	}
	if revision == 9 {
		if err := privacyCheckMiMo(s, "privacy-mimo-workspace"); err != nil {
			return err
		}
	}
	if zcode {
		if err := privacyCheckZCode(s); err != nil {
			return err
		}
	}
	if projected {
		if err := privacyCheckAntigravity(c, s); err != nil {
			return err
		}
	}
	if revision == 7 {
		ctx, cancel := context.WithTimeout(c.Ctx, 12*time.Second)
		err := until(ctx, s.done, func() (bool, error) {
			err := privacyCheckCodeBuddy(c)
			return err == nil, err
		})
		cancel()
		if err != nil {
			return fmt.Errorf("waiting for committed CodeBuddy usage: %w", err)
		}
	}
	if shape != "" {
		if err := privacyReadTimezoneFromWindow(s, shape); err != nil {
			return err
		}
	}
	if err := s.Capture(fmt.Sprintf("privacy-revision%d-authorized.png", revision)); err != nil {
		return err
	}
	if err := privacyExitReady(s); err != nil {
		return err
	}
	rows, err := readPrivacyTrace(c)
	if err != nil {
		return err
	}
	if err := verifyPrivacyTraceOrder(rows, path, false); err != nil {
		return err
	}
	if err := privacyCurrentSettings(c, path); err != nil {
		return err
	}
	if revision == 8 {
		if !slices.ContainsFunc(rows, func(e privacyTraceEntry) bool {
			return e.Event == "source_file_read" && e.Agent == "deepseek-harness" && strings.EqualFold(e.Path, privacyDSHPath(c))
		}) {
			return errors.New("missing isolated DeepSeek Harness read after consent")
		}
		if err := checkPrivacyDSH(c); err != nil {
			return err
		}
	}
	var qoderBefore []privacyProjectionRow
	if revision >= 11 && revision <= 13 {
		if !slices.ContainsFunc(rows, func(e privacyTraceEntry) bool {
			return e.Event == "source_file_read" && e.Agent == "opencode" && strings.EqualFold(e.Path, privacyOpenCodePath(c))
		}) {
			return errors.New("missing isolated OpenCode read after consent")
		}
		if err := verifyPrivacyQoderTrace(c, rows); err != nil {
			return err
		}
		qoderBefore, err = privacyQoderFacts(c)
		if err != nil {
			return err
		}
	}
	var miMoBefore []privacyProjectionRow
	if revision == 9 {
		if !slices.ContainsFunc(rows, func(e privacyTraceEntry) bool {
			return e.Event == "source_file_read" && e.Agent == "mimo" && strings.EqualFold(e.Path, privacyMiMoPath(c))
		}) {
			return errors.New("missing isolated MiMo read after consent")
		}
		miMoBefore, err = miMoFacts(c)
		if err != nil {
			return err
		}
	}
	var zcodeBefore []privacyProjectionRow
	if zcode {
		if !slices.ContainsFunc(rows, func(e privacyTraceEntry) bool {
			return e.Event == "source_file_read" && e.Agent == "zcode" && strings.EqualFold(e.Path, privacyZCodePath(c))
		}) {
			return errors.New("revision 7 did not read the isolated ZCode database after consent")
		}
		zcodeBefore, err = privacyZCodeFacts(c)
		if err != nil {
			return err
		}
	}
	var projectedBefore []privacyProjectionRow
	if revision == 7 {
		if !slices.ContainsFunc(rows, func(e privacyTraceEntry) bool {
			return e.Event == "source_file_read" && strings.EqualFold(e.Path, privacyCodeBuddyPath(c))
		}) {
			return errors.New("CodeBuddy transcript was not observed after renewed consent")
		}
	}
	if projected {
		projectedBefore, err = privacyProjectionFacts(c)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(rows, func(e privacyTraceEntry) bool {
			return e.Event == "source_root_read" && e.Projection == "native-step-model"
		}) {
			return errors.New("revision 4 did not perform the expected Antigravity native model projection after consent")
		}
	}
	if err := keepFixtures(); err != nil {
		return err
	}
	if shape != "" {
		if err := privacyAssertLegacyShape(c, shape, isolated, rows); err != nil {
			return err
		}
	}
	c.Record(fmt.Sprintf("revision%d_receipt", revision), map[string]any{"old_revision": revision, "new_revision": settings.PrivacyPolicyRevision, "trace": rows})
	if shape != "junction" {
		var verifyRestart func(*Session) error
		if revision >= 11 && revision <= 13 {
			verifyRestart = checkRevision12Sources
		}
		if revision == 9 {
			verifyRestart = func(next *Session) error { return privacyCheckMiMo(next, "privacy-mimo-workspace-restart") }
		}
		if revision == 8 {
			verifyRestart = func(s *Session) error { return checkPrivacyDSH(c) }
		}
		if zcode {
			verifyRestart = privacyCheckZCode
		}
		if projected {
			verifyRestart = func(next *Session) error { return privacyCheckAntigravity(c, next) }
		}
		if err := privacyRestart(c, net, len(rows), fmt.Sprintf("privacy-revision%d-restart.png", revision), verifyRestart); err != nil {
			return err
		}
		if err := keepFixtures(); err != nil {
			return err
		}
		if revision >= 11 && revision <= 13 {
			after, err := privacyQoderFacts(c)
			if err != nil {
				return err
			}
			if !slices.Equal(qoderBefore, after) {
				return fmt.Errorf("Qoder usage or identity changed on restart: before=%+v after=%+v", qoderBefore, after)
			}
			c.Record("qoder_before_and_after_restart", after)
		}
		if revision == 7 {
			if err := privacyCheckCodeBuddy(c); err != nil {
				return err
			}
			c.Record("codebuddy_after_reconsent_and_restart", map[string]any{"requests": 1, "total_tokens": 55})
		}
		if revision == 9 {
			after, err := miMoFacts(c)
			if err != nil {
				return err
			}
			if !slices.Equal(miMoBefore, after) {
				return errors.New("MiMo usage or identity changed on restart")
			}
			c.Record("mimo_before_and_after_restart", after)
		}
		if zcode {
			after, err := privacyZCodeFacts(c)
			if err != nil {
				return err
			}
			if !slices.Equal(zcodeBefore, after) {
				return fmt.Errorf("ZCode identity or buckets changed on restart: before=%+v after=%+v", zcodeBefore, after)
			}
			c.Record("zcode_facts_before_and_after_restart", after)
		}
		if projectedBefore != nil {
			after, err := privacyProjectionFacts(c)
			if err != nil {
				return err
			}
			if !slices.Equal(projectedBefore, after) {
				return fmt.Errorf("revision 4 Antigravity identity or buckets changed on restart: before=%+v after=%+v", projectedBefore, after)
			}
			c.Record("antigravity_projection_before_and_after_restart", after)
		}
	}
	return nil
}

func privacySameFiles(path string, before map[string]privacyFileMark) error {
	after, err := privacyFingerprint(path)
	if err != nil {
		return err
	}
	if changes := privacyChanged(before, after); len(changes) > 0 {
		return fmt.Errorf("read-only fixture changed at %s: %v", path, changes)
	}
	return nil
}

func privacyReadTimezoneFromWindow(s *Session, shape string) error {
	if err := s.Press("Settings"); err != nil {
		return err
	}
	label := "Reporting time zone"
	if _, err := s.Wait(label); err != nil {
		return err
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	expected := "Asia/Shanghai"
	if shape == "both" {
		expected = privacyIsolatedPreferences.Zone
	}
	for _, n := range nodes {
		if n.Label == label && n.Role == "popUpButton" {
			if n.Value != expected {
				return fmt.Errorf("native reporting zone = %q, expected %q", n.Value, expected)
			}
			return nil
		}
	}
	return errors.New("native reporting time zone selector not found")
}

func privacyAssertLegacyShape(c *Case, shape, isolated string, trace []privacyTraceEntry) error {
	save, err := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
	if err != nil {
		return err
	}
	var prefs *privacyPreferences
	if shape == "both" {
		prefs = &privacyIsolatedPreferences
	}
	if err := verifyPrivacyMigration(save, prefs); err != nil {
		return err
	}
	var opens []string
	rejected := false
	for _, e := range trace {
		if e.Event == "legacy_prefs_open" {
			if e.Entry != "CURRENT" {
				return fmt.Errorf("unexpected entry in legacy LevelDB open: %q", e.Entry)
			}
			opens = append(opens, e.Path)
		}
		if e.Event == "startup_diagnostics" && e.Component == "legacy preferences" && strings.Contains(strings.ToLower(e.Detail), "webview") {
			rejected = true
		}
	}
	switch shape {
	case "both":
		if len(opens) != 1 || !strings.EqualFold(opens[0], privacyLegacyDB(isolated)) {
			return fmt.Errorf("isolated migration must record exactly one read of its own LevelDB, got %v", opens)
		}
	case "missing":
		if len(opens) != 0 || save.UI == nil || !save.UI.LegacyUIPrefsMigrated || rejected {
			return fmt.Errorf("missing isolated profile was not treated as absent: opens=%v rejected=%v", opens, rejected)
		}
	case "junction":
		if len(opens) != 0 || save.UI != nil && save.UI.LegacyUIPrefsMigrated || !rejected {
			return fmt.Errorf("linked profile was not rejected before opening: opens=%v diagnostic=%v", opens, rejected)
		}
		_, preflightErr := acceptance.ValidateAcceptanceEnv(c.Root, "", acceptance.BeforeSpawn)
		if preflightErr == nil || !strings.Contains(strings.ToLower(preflightErr.Error()), "webview") {
			return fmt.Errorf("launcher preflight did not identify the fixture junction: %v", preflightErr)
		}
	default:
		return fmt.Errorf("invalid legacy profile fixture shape: %q", shape)
	}
	c.Record("legacy_preferences_isolation", map[string]any{"shape": shape, "recorded_leveldb_opens": opens,
		"supplied_and_effective_host_profiles_unchanged": true, "junction_rejected": rejected, "verified_via_real_window": true})
	return nil
}
