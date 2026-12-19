package views

import (
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/netproxy"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

type proxyDraft struct {
	loaded, submitted bool
	saved             netproxy.Config
	selection         int
	address           string
	env               []string
}

var proxyModes = [...]string{netproxy.System, netproxy.Direct, netproxy.Manual}

func (d *proxyDraft) render(c *ui.Context, p theme.Tokens, m locales.Messages, state controller.SettingState[netproxy.Config], b *Business) {
	if !d.loaded || d.saved != state.Value {
		d.saved = state.Value
		d.loaded = state.Known
		d.address = state.Value.Address
		d.selection = 0
		for i, mode := range proxyModes {
			if mode == state.Value.Mode {
				d.selection = i
			}
		}
		d.env = netproxy.EnvironmentNames()
	}
	components.Card(c, p, components.CardOptions{Title: m.ProxyTitle(), Subtitle: m.ProxyIntro()}, func() {
		if !state.Known {
			if state.Err == nil {
				ui.Text(c, m.Loading()).Role(ui.RoleStatus)
			}
			return
		}
		if _, err := state.Value.Normalized(); err != nil {
			ui.Text(c, m.ProxyConfigError()).TextColor(p.Error).FillWidth().Role(ui.RoleAlert)
		}
		settingRow(c.Key("mode"), p, m.ProxyMode(), true, func() {
			components.Segmented(c, p, components.SegmentedOptions{
				Label: m.ProxyMode(), Selected: &d.selection,
				Items:    []components.Segment{{Label: m.ProxySystem()}, {Label: m.ProxyDirect()}, {Label: m.ProxyManual()}},
				OnChange: func(int) { d.submitted = false },
			}).Disabled(state.Saving)
		})
		notes := [...]string{m.ProxySystemNote(), m.ProxyDirectNote(), m.ProxyManualNote()}
		ui.Text(c, notes[d.selection]).TextColor(p.TextSecondary).FillWidth()
		mode := proxyModes[d.selection]
		if mode == netproxy.Manual {
			ui.Column(c).Gap(6).FillWidth().Children(func() {
				ui.Text(c, m.ProxyAddress()).FontSize(13)
				field := ui.TextInput(c.Key("address"), &d.address).Label(m.ProxyAddress()).
					Placeholder("http://127.0.0.1:7897").Value(d.address).Height(34).FillWidth().
					Disabled(state.Saving).FocusRingColor(p.Accent).FocusRingOffset(2)
				if field.Changed() {
					d.submitted = false
				}
			})
		}
		next, invalid := (netproxy.Config{Mode: mode, Address: d.address}).Normalized()
		if invalid != nil && d.address != "" {
			ui.Text(c, m.ProxyInvalid()).TextColor(p.Error).FontSize(13).Role(ui.RoleAlert)
		}
		if len(d.env) > 0 {
			ui.Column(c.Key("environment")).FillWidth().Gap(4).Children(func() {
				ui.Text(c, m.ProxyEnv(strings.Join(d.env, ", "))).FontWeight(600).FontSize(13).Selectable().FillWidth()
				note := m.ProxyEnvIgnored()
				if mode == netproxy.System {
					switch {
					case slices.Contains(d.env, "HTTPS_PROXY") && slices.Contains(d.env, "NO_PROXY"):
						note = m.ProxyEnvActive()
					case slices.Contains(d.env, "HTTPS_PROXY"):
						note = m.ProxyHttps()
					case slices.Contains(d.env, "HTTP_PROXY") && !slices.Contains(d.env, "NO_PROXY"):
						note = m.ProxyOnlyHttp()
					default:
						note = m.ProxyBypass()
					}
				}
				ui.Text(c, note).FillWidth().FontSize(12).TextColor(p.TextSecondary)
			})
		}
		dirty := next != state.Value
		ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Children(func() {
			components.Button(c, p, components.ButtonOptions{
				Label: m.ProxySave(), Kind: components.Primary,
				Disabled: b.Settings == nil || state.Saving || invalid != nil || !dirty,
				OnClick:  func() { d.submitted = b.Settings.SetProxy(next) != nil },
			})
			if !state.Saving && state.Err == nil {
				if dirty {
					ui.Text(c, m.ProxyUnsaved()).FontSize(12).TextColor(p.TextSecondary)
				} else if d.submitted {
					ui.Text(c, m.ProxySaved()).Role(ui.RoleStatus).FontSize(12).TextColor(p.TextSecondary)
				}
			}
		})
		writeFeedback(c.Key("save"), p, m, state.Saving, state.Err)
	})
}
