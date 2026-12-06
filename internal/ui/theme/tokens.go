// Package theme translates the TokenScope DESIGN.md tokens to native MyGo controls.
package theme

import (
	"math"

	"github.com/egoist/mygo/ui"
)

type Tokens struct {
	Canvas, Surface, SurfaceSolid, SurfaceElevated, Glass                     ui.Color
	Fill, RowHover, Separator, SeparatorStrong                                ui.Color
	Text, TextSecondary, TextMuted                                            ui.Color
	Accent, AccentFill, AccentSoft, OnAccent                                  ui.Color
	Success, Warning, Error, Info                                             ui.Color
	ControlBG, ControlHover, ControlPressed                                   ui.Color
	ControlStroke, ControlStrokeHover, ControlRim, ControlShadow, ControlGlow ui.Color
	AccentHover, AccentPressed, SelectedGlow, FocusHalo                       ui.Color
	PopoverSolid, PopoverStroke, GlassStroke, GlassHighlight, CardShadow      ui.Color
	Ambient                                                                   [3]ui.Color
	Chart                                                                     [4]ui.Color
}

func Palette(dark bool) Tokens {
	h, a := ui.Hex, ui.RGBA
	if dark {
		return Tokens{
			Canvas: h("#0B0E14"), Surface: a(28, 28, 30, .75), SurfaceSolid: h("#1C1C1E"), SurfaceElevated: a(44, 44, 46, .85), Glass: a(28, 28, 30, .72),
			Fill: a(118, 118, 128, .24), RowHover: a(118, 118, 128, .16), Separator: a(255, 255, 255, .08), SeparatorStrong: a(255, 255, 255, .16),
			Text: h("#F5F5F7"), TextSecondary: h("#AEAEB2"), TextMuted: h("#8E8E93"),
			Accent: h("#4DA3FF"), AccentFill: h("#0060DF"), AccentSoft: a(77, 163, 255, .16), OnAccent: h("#FFFFFF"),
			Success: h("#30D158"), Warning: h("#FF9F0A"), Error: h("#FF6961"), Info: h("#64D2FF"),
			ControlBG: a(255, 255, 255, .07), ControlHover: a(255, 255, 255, .12), ControlPressed: a(255, 255, 255, .04),
			ControlStroke: a(255, 255, 255, .34), ControlStrokeHover: a(255, 255, 255, .46), ControlRim: a(255, 255, 255, .12), ControlShadow: a(0, 0, 0, .45), ControlGlow: a(255, 255, 255, .06),
			AccentHover: h("#0057CC"), AccentPressed: h("#004BB0"), SelectedGlow: a(77, 163, 255, .28), FocusHalo: a(77, 163, 255, .24),
			PopoverSolid: h("#2C2C2E"), PopoverStroke: a(255, 255, 255, .14), GlassStroke: a(255, 255, 255, .10), GlassHighlight: a(255, 255, 255, .08), CardShadow: a(0, 0, 0, .4),
			Ambient: [3]ui.Color{a(10, 132, 255, .18), a(100, 210, 255, .10), a(48, 209, 88, .06)},
			Chart:   [4]ui.Color{h("#64A0FF"), h("#FFB35C"), h("#6FD38D"), h("#F080AB")},
		}
	}
	return Tokens{
		Canvas: h("#E3E8EF"), Surface: a(255, 255, 255, .75), SurfaceSolid: h("#FFFFFF"), SurfaceElevated: a(255, 255, 255, .85), Glass: a(255, 255, 255, .72),
		Fill: a(118, 118, 128, .12), RowHover: a(118, 118, 128, .08), Separator: a(0, 0, 0, .08), SeparatorStrong: a(0, 0, 0, .14),
		Text: h("#1D1D1F"), TextSecondary: h("#515154"), TextMuted: h("#6E6E73"),
		Accent: h("#0066CC"), AccentFill: h("#0071E3"), AccentSoft: a(0, 113, 227, .10), OnAccent: h("#FFFFFF"),
		Success: h("#1E7B34"), Warning: h("#B25000"), Error: h("#D70015"), Info: h("#2F6FB0"),
		ControlBG: a(255, 255, 255, .92), ControlHover: h("#FFFFFF"), ControlPressed: a(118, 118, 128, .16),
		ControlStroke: a(0, 0, 0, .52), ControlStrokeHover: a(0, 0, 0, .56), ControlRim: a(255, 255, 255, .9), ControlShadow: a(0, 0, 0, .1), ControlGlow: a(0, 0, 0, .08),
		AccentHover: h("#0062C4"), AccentPressed: h("#00539F"), SelectedGlow: a(0, 113, 227, .12), FocusHalo: a(0, 113, 227, .18),
		PopoverSolid: h("#FFFFFF"), PopoverStroke: a(0, 0, 0, .12), GlassStroke: a(255, 255, 255, .55), GlassHighlight: a(255, 255, 255, .8), CardShadow: a(0, 0, 0, .08),
		Ambient: [3]ui.Color{a(0, 113, 227, .14), a(90, 200, 250, .12), a(52, 199, 89, .08)},
		Chart:   [4]ui.Color{h("#4C8DF6"), h("#F2A24A"), h("#5BBF7A"), h("#D65B88")},
	}
}

func Apply(c *ui.Context, dark bool) {
	p := Palette(dark)
	t := *ui.LightTheme()
	if dark {
		t = *ui.DarkTheme()
	}
	t.Background, t.Text, t.TextMuted = p.Canvas, p.Text, p.TextSecondary
	t.Surface, t.SurfaceHover, t.SurfacePressed = p.ControlBG, p.ControlHover, p.ControlPressed
	t.Border, t.Focus, t.Selection = p.ControlStroke, p.Accent, p.AccentSoft
	t.Accent, t.AccentHover, t.AccentPressed, t.AccentText = p.AccentFill, p.AccentHover, p.AccentPressed, p.OnAccent
	t.InactiveAccent = p.AccentFill
	t.Danger, t.Warning, t.Success = p.Error, p.Warning, p.Success
	t.FontSize, t.Radius = 14, 8
	c.SetTheme(&t)
}

func ContrastRatio(front, opaqueBack ui.Color) float64 {
	a, b := luminance(front.Over(opaqueBack)), luminance(opaqueBack)
	return (math.Max(a, b) + .05) / (math.Min(a, b) + .05)
}

func luminance(c ui.Color) float64 {
	linear := func(v uint8) float64 {
		s := float64(v) / 255
		if s <= .04045 {
			return s / 12.92
		}
		return math.Pow((s+.055)/1.055, 2.4)
	}
	return .2126*linear(c.R) + .7152*linear(c.G) + .0722*linear(c.B)
}
