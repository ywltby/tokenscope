package main

import (
	"fmt"
	"testing"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/ywltby/tokenscope/internal/ui/theme"

	"github.com/egoist/mygo/ui"
)

func TestNativePreviewConstructsAccessibleTableAndControls(t *testing.T) {
	preview := ui.NewTester(nativePreview(), 980, 620)
	const title = "\u7528\u91cf\u6c47\u603b"
	heading, ok := preview.AccessByRole(ui.RoleHeading, title)
	if !ok || heading.Level != 1 || !preview.HasText(title) {
		t.Fatalf("native preview heading not rendered with level 1: %+v", heading)
	}
	if refresh, ok := preview.AccessByRole(ui.RoleButton, "\u5237\u65b0"); !ok || refresh.Bounds.W <= 0 {
		t.Fatalf("native preview refresh button not rendered: %+v", refresh)
	}
	for _, item := range preview.AccessAll() {
		if item.Role == ui.RoleTable && item.Bounds.W > 0 {
			return
		}
	}
	t.Fatal("native preview table not rendered")
}

// nativePreview is a rendering witness, not a collector. It reads no product
// settings, prices, databases or agent data.
func nativePreview() func(*ui.Context) {
	var rows ui.ListState
	refreshes := 0
	return func(c *ui.Context) {
		const dark = true
		theme.Apply(c, dark)
		p := theme.Palette(dark)
		ui.Box(c).Fill().Background(p.Canvas).Children(func() {
			ambient(c, 16, 0, 520, p.Ambient[0])
			ambient(c, 384, 80, 504, p.Ambient[1])
			ambient(c, 704, 0, 450, p.Ambient[2])
			ui.Scroll(c.Key("preview-scroll")).Fill().Children(func() {
				ui.Column(c).FillWidth().MaxWidth(1200).Padding(20).Gap(20).Children(func() {
					ui.Column(c).FillWidth().Padding(20).Gap(16).Radius(14).
						Material(glass.Blur{Radius: 20}).Background(p.Surface).
						Border(1, p.GlassStroke).InsetShadow(0, 1, 0, 0, p.GlassHighlight).
						Shadow(0, 8, 32, 0, p.CardShadow).Children(func() {
						ui.Text(c, "\u7528\u91cf\u6c47\u603b").FontSize(28).FontWeight(700).Role(ui.RoleHeading).Level(1)
						ui.Text(c, "\u539f\u751f\u6e32\u67d3\u9884\u89c8\uff0c\u4ec5\u663e\u793a\u5408\u6210\u6570\u636e").TextColor(p.TextSecondary)
						ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
							ui.PrimaryButton(c, "\u5237\u65b0").Key("refresh-btn").OnClick(func() { refreshes++ })
							for _, z := range []int{100, 150, 200} {
								ui.Button(c, fmt.Sprintf("%d%%", z)).Key(fmt.Sprintf("zoom-%d", z)).
									OnClick(func() { c.SetZoom(float32(z) / 100) })
							}
						})
						ui.Textf(c, "\u5408\u6210\u8bf7\u6c42  %d", 1284+refreshes).FontSize(26).FontWeight(600).FontFeatures("tnum")
					})
					ui.Column(c).FillWidth().Padding(20).Gap(12).Radius(14).Background(p.SurfaceSolid).Children(func() {
						ui.Text(c, "\u6eda\u52a8\u8868\u9884\u89c8").FontSize(17).FontWeight(600).Role(ui.RoleHeading).Level(2)
						cols := []ui.TableColumn{
							{Title: "\u8bb0\u5f55", ID: "sample"},
							{Title: "Tokens", ID: "tokens", Width: 120, Align: ui.End},
						}
						ui.Table(c.Key("preview-table"), &rows, cols, 80, func(i, j int) {
							if j == 0 {
								ui.Textf(c, "\u5408\u6210\u8bb0\u5f55 %02d", i+1).FontSize(13)
							} else {
								ui.Textf(c, "%d", (i+1)*128).FontSize(13).FontFeatures("tnum")
							}
						}).FillWidth().Height(420)
					})
				})
			})
		})
	}
}

func ambient(c *ui.Context, x, y, size float32, tint ui.Color) {
	ui.Box(c).Absolute().Left(x).Top(y).Size(size, size*0.7).PassThrough().
		RadialGradient(ui.RadialGradient{Radius: size / 2, Stops: []ui.GradientStop{{Color: tint, At: 0}, {Color: ui.Transparent, At: 1}}})
}
