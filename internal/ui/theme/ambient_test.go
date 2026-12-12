package theme_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestAmbientCanvasRespectsReducedMotion(t *testing.T) {
	builds := 0
	view := func(c *ui.Context) {
		builds++
		theme.Ambient(c, theme.Palette(true), func() {})
	}
	still := ui.NewTesterWith(view, 320, 240, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
	first := append([]byte(nil), still.Image().Pix...)
	still.Advance(500 * time.Millisecond)
	if still.FramePending() || !bytes.Equal(first, still.Image().Pix) {
		t.Fatal("reduced motion changed the canvas or requested another frame")
	}
	canvas := theme.Palette(true).Canvas
	v := still.Image().RGBAAt(120, 95)
	if v.R == canvas.R && v.G == canvas.G && v.B == canvas.B {
		t.Fatal("the stationary canvas is missing its ambient glow")
	}
	moving := ui.NewTester(view, 320, 240)
	initialBuilds := builds
	first = append(first[:0], moving.Image().Pix...)
	moving.Advance(500 * time.Millisecond)
	if !moving.FramePending() || bytes.Equal(first, moving.Image().Pix) {
		t.Fatal("the canvas did not animate with motion enabled")
	}
	if builds != initialBuilds {
		t.Fatalf("ambient-only frames rebuilt the view %d times", builds-initialBuilds)
	}
}

func TestAmbientFadesAcrossMovingAndStationaryEdges(t *testing.T) {
	for _, size := range [][2]int{{980, 620}, {1280, 820}} {
		for _, dark := range []bool{false, true} {
			for _, reduced := range []bool{false, true} {
				w, h := size[0], size[1]
				view := func(c *ui.Context) {
					theme.Ambient(c, theme.Palette(dark), func() {})
				}
				// Run the animation clock on a small canvas. Resize the same
				// window at the sampled phase to paint only one full frame.
				tt := ui.NewTesterWith(view, 32, 24, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: reduced}})
				// In six seconds the 24s foreground moves by (58,24).
				// Its old clip has a right edge at 58% and a bottom at 80%.
				dx, dy := 0, 0
				tt.Advance(6 * time.Second)
				if !reduced {
					dx, dy = 58, 24
				}
				tt.SetSize(w, h)
				img := tt.Image()
				peak := 0
				for i := -5; i <= 5; i++ {
					for _, pair := range [][4]int{
						{58*w/100 + dx + i, 27*h/100 + dy, 1, 0},
						{20*w/100 + dx, 80*h/100 + dy + i, 0, 1},
					} {
						v := img.PixOffset(pair[0], pair[1])
						u := img.PixOffset(pair[0]-pair[2], pair[1]-pair[3])
						for k := range 3 {
							x, y := int(img.Pix[v+k]), int(img.Pix[u+k])
							peak = max(peak, x-y, y-x)
						}
					}
				}
				if peak > 2 {
					t.Errorf("%dx%d dark=%v reduced=%v: abrupt ambient step %d", w, h, dark, reduced, peak)
				}
			}
		}
	}
}

func TestAmbientDoesNotInterceptPointer(t *testing.T) {
	clicks := 0
	tt := ui.NewTester(func(c *ui.Context) {
		theme.Ambient(c, theme.Palette(false), func() {
			if ui.ButtonBase(c).Size(100, 100).Label("foreground").Clicked() {
				clicks++
			}
		})
	}, 320, 240)
	tt.ClickAt(45, 45)
	tt.Frame()
	if clicks != 1 {
		t.Fatalf("foreground received %d clicks", clicks)
	}
}

func TestAmbientCanvasStaysBehindContent(t *testing.T) {
	p := theme.Palette(true)
	tt := ui.NewTesterWith(func(c *ui.Context) {
		theme.Ambient(c, p, func() {
			ui.Box(c).Size(170, 160).Background(p.SurfaceSolid)
		})
	}, 320, 240, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
	v := tt.Image().RGBAAt(120, 95)
	if v.R != p.SurfaceSolid.R || v.G != p.SurfaceSolid.G || v.B != p.SurfaceSolid.B {
		t.Fatalf("ambient glow painted over the content: %v", v)
	}
}
