package e2e

import (
	"fmt"
	"image"
	"image/color"
	"slices"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

type ambientEdge struct {
	X, Y              int
	Step, Left, Right int
}

// The moving right edge of the first glow travels around 58% of the
// viewport. Scan the clear strip to the right of the filter controls.
// Use the median across nine rows to ignore isolated dithering pixels.
func uiAmbientEdge(img image.Image, y int) (ambientEdge, error) {
	b := img.Bounds()
	start, end := b.Min.X+b.Dx()*48/100, b.Min.X+b.Dx()*72/100
	if y-4 < b.Min.Y || y+4 >= b.Max.Y || start-17 < b.Min.X || end+16 >= b.Max.X {
		return ambientEdge{}, fmt.Errorf("no clear ambient sample at y=%d in %v", y, b)
	}
	diff := func(a, b uint8) int { return int(max(a, b)) - int(min(a, b)) }
	step := func(x int) int {
		var d [9]int
		for i := range d {
			left := color.NRGBAModel.Convert(img.At(x-1, y+i-4)).(color.NRGBA)
			right := color.NRGBAModel.Convert(img.At(x, y+i-4)).(color.NRGBA)
			d[i] = max(diff(left.R, right.R), diff(left.G, right.G), diff(left.B, right.B))
		}
		slices.Sort(d[:])
		return d[4]
	}
	e := ambientEdge{X: start, Y: y}
	for x := start; x < end; x++ {
		if n := step(x); n > e.Step {
			e.Step, e.X = n, x
		}
	}
	for i := 4; i <= 16; i++ {
		e.Left = max(e.Left, step(e.X-i))
		e.Right = max(e.Right, step(e.X+i))
	}
	if e.Step > 2 {
		return e, fmt.Errorf("visible ambient discontinuity at (%d,%d): RGB step %d, neighbors %d and %d", e.X, e.Y, e.Step, e.Left, e.Right)
	}
	return e, nil
}

func uiCheckAmbient(c *Case, tag string, dark bool, size [2]int, client image.Image, filter image.Rectangle) error {
	// OS client pixels and a deterministic, reduced-motion rendering are
	// separate evidence. Never change the user's Windows motion preference.
	y := (filter.Min.Y + filter.Max.Y) / 2
	live, err := uiAmbientEdge(client, y)
	c.Record("ambient_client_"+tag, live)
	if err != nil {
		return err
	}
	still := ui.NewTesterWith(func(ctx *ui.Context) {
		theme.Ambient(ctx, theme.Palette(dark), func() {})
	}, size[0], size[1], ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
	stillY := y * size[1] / client.Bounds().Dy()
	base, err := uiAmbientEdge(still.Image(), stillY)
	c.Record("ambient_reduced_motion_"+tag, base)
	if err != nil {
		return err
	}
	still.Advance(time.Second)
	next, err := uiAmbientEdge(still.Image(), stillY)
	if err != nil || next != base || still.FramePending() {
		return fmt.Errorf("%s reduced motion changed: %v to %v (%v)", tag, base, next, err)
	}
	return nil
}
