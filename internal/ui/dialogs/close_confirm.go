package dialogs

import (
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func CloseConfirm(c *ui.Context, p theme.Tokens, m locales.Messages, open *bool, choose func(controller.CloseAction, bool)) {
	CloseConfirmWithError(c, p, m, open, nil, choose)
}

func CloseConfirmWithError(c *ui.Context, p theme.Tokens, m locales.Messages, open *bool, failure func() error, choose func(controller.CloseAction, bool)) {
	dialog(c, p, open, m.CloseTitle(), 420, func() {
		if failure != nil {
			if err := failure(); err != nil {
				ui.Text(c, err.Error()).Role(ui.RoleAlert).TextColor(p.Error)
			}
		}
		remember := ui.Local(ui.Box(c), "remember", func() bool { return false })
		ui.Text(c, m.CloseNote())
		ui.Checkbox(c, remember, m.RememberChoice())
		resolve := func(action controller.CloseAction) { *open = false; choose(action, *remember); *remember = false }
		dialogActions(c, func() {
			components.Button(c, p, components.ButtonOptions{Label: m.Cancel(), OnClick: func() { *open = false; *remember = false }})
			components.Button(c, p, components.ButtonOptions{Label: m.Minimize(), OnClick: func() { resolve(controller.CloseMinimize) }})
			components.Button(c, p, components.ButtonOptions{Label: m.Exit(), Kind: components.Danger, OnClick: func() { resolve(controller.CloseQuit) }})
		})
	})
}
