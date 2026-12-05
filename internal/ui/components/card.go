package components

import (
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

type CardOptions struct {
	Title, Subtitle string
	Heading         func()
	Actions         func()
}

func Card(c *ui.Context, p theme.Tokens, options CardOptions, body func()) ui.Element {
	return ui.Column(c).FillWidth().Padding(20).Gap(16).Radius(14).
		Material(theme.GlassSurface(p.Surface, 20)).Border(1, p.GlassStroke).
		InsetShadow(0, 1, 0, 0, p.GlassHighlight).Shadow(0, 8, 32, 0, p.CardShadow).
		Children(func() {
			if options.Title != "" || options.Subtitle != "" || options.Heading != nil || options.Actions != nil {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
					ui.Column(c).Grow(1).Gap(4).Children(func() {
						if options.Heading != nil {
							options.Heading()
						} else if options.Title != "" {
							ui.Text(c, options.Title).FontSize(17).FontWeight(600).
								TextColor(p.Text).Role(ui.RoleHeading).Level(2)
						}
						if options.Subtitle != "" {
							ui.Text(c, options.Subtitle).FontSize(12).TextColor(p.TextSecondary)
						}
					})
					if options.Actions != nil {
						options.Actions()
					}
				})
			}
			if body != nil {
				body()
			}
		})
}
