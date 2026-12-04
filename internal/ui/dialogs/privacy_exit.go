package dialogs

import (
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func PrivacyExit(c *ui.Context, p theme.Tokens, m locales.Messages, open *bool, quit func()) {
	dialog(c, p, open, m.ExitTitle(), 420, func() {
		ui.Text(c, m.PrivacyExitNote())
		dialogActions(c, func() {
			components.Button(c, p, components.ButtonOptions{Label: m.Cancel(), OnClick: func() { *open = false }})
			components.Button(c, p, components.ButtonOptions{Label: m.Exit(), Kind: components.Danger, OnClick: func() { *open = false; quit() }})
		})
	})
}
