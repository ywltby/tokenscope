package dialogs

import (
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func SourceResetConfirm(c *ui.Context, p theme.Tokens, m locales.Messages, app string, open *bool, reset func()) {
	dialog(c, p, open, m.ResetSourceTitle(app), 420, func() {
		ui.Text(c, m.ResetSourceNote())
		dialogActions(c, func() {
			components.Button(c, p, components.ButtonOptions{Label: m.Cancel(), OnClick: func() { *open = false }})
			components.Button(c, p, components.ButtonOptions{Label: m.ConfirmReset(), Kind: components.Primary, OnClick: func() { *open = false; reset() }})
		})
	})
}

func LegacyIDEConfirm(c *ui.Context, p theme.Tokens, m locales.Messages, open *bool, enable func()) {
	dialog(c, p, open, m.LegacyIDEConfirmTitle(model.AntigravityIDEName), 500, func() {
		ui.Text(c, m.LegacyIDEConfirmScope())
		ui.Text(c, m.LegacyIDEConfirmPrivacy()).TextColor(p.TextSecondary)
		dialogActions(c, func() {
			components.Button(c, p, components.ButtonOptions{Label: m.Cancel(), OnClick: func() { *open = false }})
			components.Button(c, p, components.ButtonOptions{Label: m.LegacyIDEEnable(), Kind: components.Primary, OnClick: func() { *open = false; enable() }})
		})
	})
}
