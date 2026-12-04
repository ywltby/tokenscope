package theme_test

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestGlassBlursItsBackdropAndRespectsReducedTransparency(t *testing.T) {
	view := func(c *ui.Context) {
		ui.Box(c).Fill().Background(ui.RGB(255, 0, 0)).Children(func() {
			ui.Box(c.Key("blue")).Absolute().Left(48).Top(0).Size(48, 64).Background(ui.RGB(0, 0, 255))
			ui.Box(c.Key("glass")).Absolute().Left(12).Top(10).Size(72, 44).
				Material(theme.GlassSurface(ui.Transparent, 8)).Radius(10)
		})
	}
	normal := ui.NewTester(view, 96, 64).Image()
	if p := normal.RGBAAt(46, 32); p.R == 0 || p.B < 20 {
		t.Fatalf("glass did not blur the red/blue boundary: %v", p)
	}
	if p := normal.RGBAAt(12, 10); p.R != 255 || p.B != 0 {
		t.Fatalf("glass blurred outside its rounded corner: %v", p)
	}
	reduced := ui.NewTesterWith(view, 96, 64, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceTransparency: true},
	}).Image()
	if p := reduced.RGBAAt(46, 32); p.B != 0 {
		t.Fatalf("reduced transparency still blurred the backdrop: %v", p)
	}
}
