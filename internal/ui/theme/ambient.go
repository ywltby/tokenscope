package theme

import (
	"math"
	"time"

	"github.com/egoist/mygo/ui"
)

// Ambient paints the fixed canvas behind the content and its scroll containers.
func Ambient(c *ui.Context, p Tokens, content func()) {
	ui.Box(c).Fill().Clip().Background(p.Canvas).Children(func() {
		ui.Box(c.Key("ambient")).Absolute().Left(0).Right(0).Top(0).Bottom(0).ZIndex(-1).PassThrough().Children(func() {
			glow(c.Key("ambient-front"), p, [3]ui.Point{{X: -.18, Y: -.25}, {X: .24, Y: -.08}, {X: .54, Y: -.18}}, 24*time.Second, 1)
			glow(c.Key("ambient-back"), p, [3]ui.Point{{X: .56, Y: .33}, {X: .05, Y: .42}, {X: .32, Y: .22}}, 32*time.Second, .5)
		})
		content()
	})
}

func glow(c *ui.Context, p Tokens, positions [3]ui.Point, period time.Duration, opacity float32) {
	wave := ui.Box(c).Absolute().Left(0).Right(0).Top(0).Bottom(0).PassThrough().Opacity(opacity)
	start := *ui.Local(wave, "start", c.Now)
	wave.Draw(func(painter *ui.Painter, area ui.Rect) {
		var motion ui.Transform
		if !painter.Preferences().ReduceMotion {
			phase := float64(painter.Now().Sub(start)%period) / float64(period) * 2 * math.Pi
			motion = ui.Translation(float32(math.Sin(phase))*58, float32(1-math.Cos(phase))*24)
			painter.AnimationFrameRate(30)
		}
		painter.Transform(motion, 0, 0, func() {
			for i, at := range positions {
				box := ui.Rect{X: area.X + area.W*at.X, Y: area.Y + area.H*at.Y, W: area.W * .76, H: area.H * 1.05}
				// MyGo's default radius reaches the farthest corner. Fade out
				// one DIP before the nearest side so clipping cannot cut a
				// still-visible gradient as the wave moves.
				radius := max(.5, min(box.W, box.H)/2-1)
				painter.FillRadialGradient(box, ui.RadialGradient{Radius: radius, Stops: []ui.GradientStop{
					{Color: p.Ambient[i], At: 0}, {Color: ui.Transparent, At: 1},
				}}, 0)
			}
		})
	})
}
