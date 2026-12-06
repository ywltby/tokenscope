//go:build acceptance

package main

import (
	"strconv"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func (p desktopProbe) render(c *ui.Context) bool {
	if !p.edges {
		return false
	}
	tokens := theme.Palette(c.Theme().Dark)
	ui.Box(c).Fill().Background(tokens.Canvas).Children(func() {
		for i := range 4 {
			slot := ui.Box(c.Key(i)).Absolute().Width(112).Height(42)
			if i%2 == 0 {
				slot.Left(3)
			} else {
				slot.Right(3)
			}
			if i < 2 {
				slot.Top(3)
			} else {
				slot.Bottom(3)
			}
			slot.Children(func() {
				components.CostPopover(c.Key(i), tokens, components.CostPopoverOptions{
					Locale: "en", Amount: strconv.Itoa(i+1) + ".000000001", FontSize: 16,
					Parts: []components.CostPart{{Label: "Fixture portion", Amount: strconv.Itoa(i+1) + ".000000001"}},
				})
			})
		}
	})
	return true
}
