package theme_test

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestDesignTokensMeetWCAGContrast(t *testing.T) {
	for _, dark := range []bool{false, true} {
		p := theme.Palette(dark)
		if ratio := theme.ContrastRatio(p.Text, p.SurfaceSolid); ratio < 4.5 {
			t.Fatalf("dark=%v text/surface contrast = %.2f, want >= 4.5", dark, ratio)
		}
		if ratio := theme.ContrastRatio(p.OnAccent, p.AccentFill); ratio < 4.5 {
			t.Fatalf("dark=%v onAccent/accentFill contrast = %.2f, want >= 4.5", dark, ratio)
		}
		if ratio := theme.ContrastRatio(p.ControlStroke, p.Canvas); ratio < 3.0 {
			t.Fatalf("dark=%v controlStroke/canvas contrast = %.2f, want >= 3.0", dark, ratio)
		}
	}
}

func TestHeadlessTesterRendersChineseGlassCard(t *testing.T) {
	view := func(c *ui.Context) {
		theme.Apply(c, false)
		ui.Column(c).Fill().Padding(20).Children(func() {
			ui.Text(c, "用量汇总").Role(ui.RoleHeading).Level(1)
			ui.PrimaryButton(c, "刷新").Key("refresh-btn")
		})
	}
	tt := ui.NewTester(view, 980, 620)
	if !tt.HasText("用量汇总") {
		t.Fatalf("missing Chinese heading in texts: %q", tt.Texts())
	}
	if btn, ok := tt.AccessByRole(ui.RoleButton, "刷新"); !ok || btn.Bounds.W <= 0 {
		t.Fatalf("refresh button missing from accessibility tree: %+v", btn)
	}
}
