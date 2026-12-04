package views

import (
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/dialogs"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func (v *SettingsView) about(c *ui.Context, p theme.Tokens, m locales.Messages, version func() string, diagnostics func() []string) {
	components.Card(c, p, components.CardOptions{Title: "TokenScope", Subtitle: m.AboutDescription()}, func() {
		running := ""
		if version != nil {
			running = version()
		}
		if strings.TrimSpace(running) == "" {
			running = m.VersionUnavailable()
		}
		settingRow(c.Key("version"), p, m.Version(), true, func() {
			ui.Text(c, running).FontFeatures("tnum").Selectable()
		})
		ui.Row(c).Gap(8).Children(func() {
			components.Button(c, p, components.ButtonOptions{Label: m.PrivacyPolicy(), OnClick: func() { v.legal = dialogs.Policy; v.legalOpen = true }})
			components.Button(c, p, components.ButtonOptions{Label: m.LicenseAgreement(), OnClick: func() { v.legal = dialogs.Terms; v.legalOpen = true }})
		})
		if diagnostics != nil {
			if issues := diagnostics(); len(issues) > 0 {
				ui.Text(c, m.StartupIssues()).Role(ui.RoleHeading).Level(3).FontWeight(600)
				for _, issue := range issues {
					ui.Text(c, issue).Selectable().TextColor(p.TextSecondary)
				}
			}
		}
	})
}
