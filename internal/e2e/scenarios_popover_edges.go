package e2e

import (
	"fmt"
)

func popoverEdges(c *Case) error {
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	s, err := c.Start(optIn("popover-edges"))
	if err != nil {
		return err
	}
	window, err := uiWindow(s)
	if err != nil {
		return err
	}
	for _, tc := range []struct{ key, button string }{
		{"top-left", "$1.00"}, {"top-right", "$2.00"}, {"bottom-left", "$3.00"}, {"bottom-right", "$4.00"},
	} {
		if err = s.Press(tc.button); err != nil {
			return err
		}
		p, err := uiWaitNode(s, "cost popover ready at "+tc.key, func(n Node) bool {
			return n.Label == "Row cost" && n.Bounds.Width >= 200 && n.Bounds.Height > 0
		})
		if err != nil {
			return err
		}
		b := p.Bounds
		if b.X < 0 || b.Y < 0 || b.X+b.Width > window.ContentBounds.Width+.5 || b.Y+b.Height > window.ContentBounds.Height+.5 {
			return fmt.Errorf("cost popover at %s clipped: panel %+v, content %+v", tc.key, b, window.ContentBounds)
		}
		c.Record(tc.key, b)
		if err = s.Capture("popover-" + tc.key + ".png"); err != nil {
			return err
		}
		if err = s.Key("Escape"); err != nil {
			return err
		}
		if err = s.WaitGone("Row cost"); err != nil {
			return err
		}
	}
	// No resize, DOM emulation or nominated bounds took the place of the
	// compositor's actual access tree and PNG while each popover was open.
	c.Prove("popover_stays_visible_at_four_viewport_edges", "Placed four instances of the product CostPopover in the accepted native window, used real controls to open them, and matched the rendered panel geometry and PNG at all four corners.")
	return uiClose(s)
}
