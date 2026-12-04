package components

import (
	"image/color"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestCardGlassesBackdropAndMaintainsTitle(t *testing.T) {
	p := theme.Palette(false)
	tt := ui.NewTester(func(c *ui.Context) {
		theme.Apply(c, false)
		ui.Box(c).Fill().Background(p.Canvas).Children(func() {
			ui.Box(c).Absolute().Left(0).Top(0).Size(120, 160).ZIndex(-1).Background(p.AccentFill)
			Card(c, p, CardOptions{Title: "聚合"}, func() {
				ui.Box(c).Size(200, 80)
			})
		})
	}, 240, 160)
	if _, ok := tt.AccessByRole(ui.RoleHeading, "聚合"); !ok {
		t.Fatal("card title is missing from the accessibility tree")
	}
	img := tt.Image()
	left, edge, right := img.RGBAAt(60, 95), img.RGBAAt(120, 95), img.RGBAAt(180, 95)
	if !(left.R < edge.R && edge.R < right.R && left.R > p.AccentFill.R) {
		t.Fatalf("expected tinted, blurred transition across the backdrop edge: %v, %v, %v", left, edge, right)
	}
}

func TestButtonMaterialAndNativeKeyboardAction(t *testing.T) {
	p := theme.Palette(false)
	clicks := 0
	tt := ui.NewTester(func(c *ui.Context) {
		theme.Apply(c, false)
		ui.Row(c).Padding(16).Gap(12).Children(func() {
			for _, spec := range []struct {
				label string
				kind  ButtonKind
			}{
				{"Primary", Primary}, {"Secondary", Secondary}, {"Danger", Danger}, {"Text", Text},
			} {
				Button(c, p, ButtonOptions{Label: spec.label, Kind: spec.kind, OnClick: func() { clicks++ }})
			}
			Button(c, p, ButtonOptions{Label: "Disabled", Disabled: true, OnClick: func() { clicks++ }})
		})
	}, 640, 110)
	for _, label := range []string{"Primary", "Secondary", "Danger", "Text", "Disabled"} {
		if node, ok := tt.AccessByRole(ui.RoleButton, label); !ok || node.Bounds.H < 32 {
			t.Fatalf("button %q did not have an accessible 32px target: %+v", label, node)
		}
	}
	primary, _ := tt.AccessByRole(ui.RoleButton, "Primary")
	x, y := int(primary.Bounds.X+8), int(primary.Bounds.Y+20)
	for _, state := range []struct {
		fill ui.Color
		act  func()
	}{
		{p.AccentFill, func() {}},
		{p.AccentHover, func() { tt.Move(float32(x), float32(y)) }},
		{p.AccentPressed, func() { tt.Press(float32(x), float32(y)) }},
	} {
		state.act()
		want := color.RGBA{R: state.fill.R, G: state.fill.G, B: state.fill.B, A: 255}
		if got := tt.Image().RGBAAt(x, y); got != want {
			t.Fatalf("primary button color = %v, want %v", got, want)
		}
	}
	tt.Release(float32(x), float32(y))
	tt.Key(0, ui.KeyEnter)
	if err := tt.Click("Disabled"); err != nil {
		t.Fatal(err)
	}
	if clicks != 2 {
		t.Fatalf("activation count = %d, want one click and one Enter", clicks)
	}
}
