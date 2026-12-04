package charts

import (
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestTrendChartFilterTransitionPaintsAnIntermediateBar(t *testing.T) {
	var state State
	o := chartFixture(aggregate.ByDay, 2)
	o.Groups[0].Tokens = model.TokenCounts{Input: 20}.ToBig()
	o.Groups[1].Tokens = model.TokenCounts{Output: 100}.ToBig()
	tt := ui.NewTesterWith(func(c *ui.Context) {
		TrendChart(c, &state, o)
	}, 980, 620, ui.TesterOptions{Now: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)})
	input := theme.Palette(false).Chart[0]
	countInputs := func(img *image.RGBA) int {
		want := color.RGBA{R: input.R, G: input.G, B: input.B, A: 255}
		n := 0
		for y := range img.Bounds().Dy() {
			for x := range img.Bounds().Dx() {
				if img.RGBAAt(x, y) == want {
					n++
				}
			}
		}
		return n
	}
	before := countInputs(tt.Image())
	o.Revision = "new-filter"
	o.Groups = append([]aggregate.Group(nil), o.Groups...)
	o.Groups[0].Tokens = model.TokenCounts{Input: 80}.ToBig()
	tt.Frame()
	first := countInputs(tt.Image())
	tt.Advance(90 * time.Millisecond)
	middle := countInputs(tt.Image())
	tt.Advance(220 * time.Millisecond)
	after := countInputs(tt.Image())
	if before == 0 || first != before || middle <= first || middle >= after {
		t.Fatalf("输入柱像素数应从旧值经中间值增至新值，实际 %d → %d → %d → %d", before, first, middle, after)
	}
}
