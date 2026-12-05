package components

import (
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

type ButtonKind uint8

const (
	Secondary ButtonKind = iota
	Primary
	Danger
	Text
)

type ButtonOptions struct {
	Label, Description string
	Kind               ButtonKind
	Selected, Disabled bool
	OnClick            func()
	Content            func()
}

func Button(c *ui.Context, p theme.Tokens, options ButtonOptions) ui.Element {
	button := ui.ButtonBase(c).Role(ui.RoleButton).Label(options.Label).Description(options.Description).
		MinWidth(32).MinHeight(32).Padding(4, 12).Radius(8).FocusRingColor(p.Accent).FocusRingOffset(2).
		Disabled(options.Disabled).DimDisabled(false).OnClick(options.OnClick)
	base, hover, pressed := p.ControlBG, p.ControlHover, p.ControlPressed
	text, stroke, hoverStroke := p.Text, p.ControlStroke, p.ControlStrokeHover
	weight := 400
	switch options.Kind {
	case Primary:
		base, hover, pressed = p.AccentFill, p.AccentHover, p.AccentPressed
		text, stroke, hoverStroke = p.OnAccent, ui.Transparent, ui.Transparent
	case Danger:
		text, stroke, hoverStroke = p.Error, p.Error, p.Error
	case Text:
		base, hover, pressed = ui.Transparent, p.RowHover, p.ControlPressed
		text, stroke, hoverStroke = p.Accent, ui.Transparent, ui.Transparent
		button.Padding(4, 8)
	}
	if options.Selected {
		base, hover, text = p.AccentSoft, p.AccentSoft, p.Text
		stroke, hoverStroke, weight = p.Accent, p.Accent, 600
	}
	bg := base
	if options.Disabled {
		button.Opacity(.5)
	} else if button.Pressed() {
		bg, stroke = pressed, hoverStroke
	} else {
		if button.Hovered() {
			bg, stroke = hover, hoverStroke
			if options.Kind != Text {
				button.Shadow(0, 2, 8, 0, p.ControlGlow)
			}
		}
		if options.Selected {
			button.Shadow(0, 0, 6, 2, p.SelectedGlow)
		} else if options.Kind != Text {
			button.InsetShadow(0, 1, 0, 0, p.ControlRim).Shadow(0, 1, 2, 0, p.ControlShadow)
		}
		if button.FocusVisible() {
			button.Shadow(0, 0, 0, 6, p.FocusHalo)
		}
	}
	return button.Background(bg).Border(1, stroke).TextColor(text).Children(func() {
		if options.Content != nil {
			options.Content()
		} else {
			ui.Text(c, options.Label).FontSize(14).FontWeight(weight).SingleLine()
		}
	})
}
