package e2e

import (
	"time"

	"github.com/ywltby/tokenscope/internal/core/netproxy"
)

// The acceptance client must keep using the isolated pricing server even
// with an unreachable manual proxy and proxy environment overrides.
const fixtureProxy = "http://127.0.0.1:2"

func businessProxyModes(s *Session) error {
	c := s.Case
	if err := businessGoSettings(s, "Proxy"); err != nil {
		return err
	}
	if _, err := s.Wait("Detected environment variables: HTTPS_PROXY, NO_PROXY"); err != nil {
		return err
	}
	if err := uiVisualSettle(c); err != nil {
		return err
	}
	if err := s.Capture("proxy-system"); err != nil {
		return err
	}
	for _, tc := range []struct{ label, mode, address string }{{"Direct", netproxy.Direct, ""}, {"Manual", netproxy.Manual, fixtureProxy}} {
		if err := s.Press(tc.label); err != nil {
			return err
		}
		if _, err := s.Wait("This mode ignores these variables."); err != nil {
			return err
		}
		if tc.mode == netproxy.Manual {
			field, err := uiWaitNode(s, "manual proxy address", func(n Node) bool { return n.Label == "Proxy address" && n.Role == "textField" })
			if err != nil {
				return err
			}
			x, y := field.Bounds.Center()
			if err = s.Click(x, y); err != nil {
				return err
			}
			if err = s.Client.Input(c.Ctx, s.Window, InputEvent{Type: "text", Text: tc.address}); err != nil {
				return err
			}
		}
		before, err := businessTrace(c)
		if err != nil {
			return err
		}
		if _, err = panelControl(s, "Save proxy settings", true); err != nil {
			return err
		}
		if err = s.Press("Save proxy settings"); err != nil {
			return err
		}
		if err = uiEventually(c.Ctx, 8*time.Second, "proxy settings persisted", func() (bool, error) {
			saved, err := settingsUpdatedSince(c, len(before))
			if !saved || err != nil {
				return false, err
			}
			cfg, err := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
			return cfg.Proxy.Mode == tc.mode && cfg.Proxy.Address == tc.address, err
		}); err != nil {
			return err
		}
		if _, err = s.Wait("Proxy settings saved"); err != nil {
			return err
		}
	}
	if err := uiVisualSettle(c); err != nil {
		return err
	}
	if err := s.Capture("proxy-manual"); err != nil {
		return err
	}
	c.Record("proxy_modes", []string{"system", "direct", "manual"})
	return nil
}
