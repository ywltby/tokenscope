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
