package views

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/netproxy"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
	"github.com/ywltby/tokenscope/locales"
)

func TestPriceNoticeExplainsProxyProblems(t *testing.T) {
	for _, locale := range []string{"zh-Hans", "en"} {
		m := locales.In(locale)
		for _, tc := range []struct {
			err  error
			hint string
		}{
			{netproxy.ErrSystem, m.ProxySystemProblem()},
			{netproxy.ErrEnvironment, m.ProxyEnvProblem()},
			{netproxy.ErrInvalid, m.ProxyProblem()},
			{netproxy.ErrConnection, m.ProxyProblem()},
		} {
			outcomes := []controller.PriceSyncOutcome{{Source: "models.dev", Err: tc.err}, {Source: "OpenRouter", Err: tc.err}}
			for _, partial := range []bool{false, true} {
				if partial {
					outcomes[1].Err = nil
				}
				notices := priceNotice(m, controller.PricingSnapshot{SyncOutcomes: outcomes}, &controller.Resources{})
				if len(notices) != 1 || !strings.Contains(notices[0].Text, tc.hint) || len(notices[0].Actions) != 1 {
					t.Fatal(locale, notices)
				}
			}
		}
	}
}

func TestProxyTabModesHintsAndPersistence(t *testing.T) {
	for _, width := range []int{980, 1280} {
		t.Setenv("HTTPS_PROXY", "http://user:private@localhost:7897")
		t.Setenv("HTTP_PROXY", "http://private.example:7897")
		t.Setenv("NO_PROXY", "corp.example")
		p := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
		load := func() (settings.Settings, error) { return settings.Load(p) }
		prefs := controller.NewSettingsController(controller.SettingsDeps{
			Load: load,
			Save: func(fn func(*settings.Settings) error) error { return settings.Update(p, fn) },
		})
		<-prefs.Refresh()
		tt := newViewTester(readyRoot(t, &Business{Settings: prefs}).Render, width, 620)
		tt.SetLocale("en")
		click(t, tt, "Settings")
		click(t, tt, "Proxy")
		present(t, tt, "Detected environment variables: HTTPS_PROXY, HTTP_PROXY, NO_PROXY")
		if strings.Contains(strings.Join(tt.Texts(), " "), "private") {
			t.Fatal("environment values must stay private")
		}
		save := func(mode, addr string) {
			t.Helper()
			click(t, tt, "Save proxy settings")
			// The write may finish between Frame and Snapshot. Wait for
			// the confirmed value and the frame that actually renders it.
			eventuallyFrame(t, tt, func() bool {
				s := prefs.Snapshot().Proxy
				_, visible := tt.Find("Proxy settings saved")
				return !s.Saving && s.Err == nil && s.Value.Mode == mode && s.Value.Address == addr && visible
			})
			s, err := load()
			if err != nil || s.Proxy.Mode != mode || s.Proxy.Address != addr {
				t.Fatalf("%+v %v", s.Proxy, err)
			}
		}
		click(t, tt, "Direct")
		present(t, tt, "This mode ignores these variables.")
		save(netproxy.Direct, "")
		click(t, tt, "Manual")
		field, ok := tt.AccessByRole(ui.RoleTextField, "Proxy address")
		if !ok {
			t.Fatal(tt.Texts())
		}
		tt.ClickAt(field.Bounds.X+10, field.Bounds.Y+12)
		tt.Type("invalid")
		tt.Frame()
		present(t, tt, "Invalid address. Check the scheme, host and port.")
		tt.Key(ui.Ctrl, ui.KeyA)
		tt.Type("http://127.0.0.1:7897")
		tt.Frame()
		save(netproxy.Manual, "http://127.0.0.1:7897")
		click(t, tt, "General")
		click(t, tt, "Proxy")
		click(t, tt, "Use system proxy")
		save(netproxy.System, "")
		absent(t, tt, "Proxy address")
	}
}

func TestChineseProxyEnvironmentHints(t *testing.T) {
	m := locales.In("zh-Hans")
	for _, tc := range []struct{ names, note string }{
		{"", ""},
		{"HTTP_PROXY", m.ProxyOnlyHttp()},
		{"NO_PROXY", m.ProxyBypass()},
		{"HTTP_PROXY, NO_PROXY", m.ProxyBypass()},
		{"HTTPS_PROXY", "两个价格来源都优先使用 HTTPS_PROXY，覆盖 Windows 代理设置。"},
		{"HTTPS_PROXY, HTTP_PROXY, NO_PROXY", m.ProxyEnvActive()},
	} {
		t.Run(tc.names, func(t *testing.T) {
			for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
				value := ""
				if strings.Contains(tc.names, name) {
					value = "private.example:7897"
				}
				t.Setenv(name, value)
			}
			prefs := controller.NewSettingsController(controller.SettingsDeps{
				Load: func() (settings.Settings, error) { return settings.Default(), nil },
				Save: func(func(*settings.Settings) error) error { t.Error("unexpected settings write"); return nil },
			})
			<-prefs.Refresh()
			tt := newViewTester(readyRoot(t, &Business{Settings: prefs}).Render, 980, 620)
			tt.SetLocale("zh-Hans")
			click(t, tt, m.Settings())
			click(t, tt, m.Proxy())
			present(t, tt, m.ProxyTitle())
			texts := strings.Join(tt.Texts(), " ")
			if strings.Contains(texts, "private.example") {
				t.Fatal("leaked a variable value")
			}
			if tc.names == "" {
				if strings.Contains(texts, "检测到环境变量") {
					t.Fatal("unexpected hint")
				}
				return
			}
			present(t, tt, m.ProxyEnv(tc.names))
			present(t, tt, tc.note)
			for _, mode := range []string{m.ProxyDirect(), m.ProxyManual()} {
				click(t, tt, mode)
				present(t, tt, m.ProxyEnv(tc.names))
				present(t, tt, m.ProxyEnvIgnored())
				absent(t, tt, tc.note)
			}
		})
	}
}
