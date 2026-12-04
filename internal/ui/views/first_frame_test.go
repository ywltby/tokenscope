package views

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/testutil"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func newViewTester(view func(*ui.Context), w, h int) *ui.Tester {
	return ui.NewTesterWith(view, w, h, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
}

func TestQuarantinedFirstFrameUsesSystemCanvas(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	g := privacy.NewGate(privacy.Options[Business]{SettingsPath: path})
	for _, dark := range []bool{false, true} {
		v := NewRoot(RootOptions{Gate: g, Context: t.Context()})
		tt := ui.NewTesterWith(v.Render, 980, 620, ui.TesterOptions{Dark: dark, Preferences: ui.Preferences{ReduceMotion: true}})
		got := tt.Image().RGBAAt(3, 616)
		p := theme.Palette(dark).Canvas
		if got.R != p.R || got.G != p.G || got.B != p.B || got.A != 255 {
			t.Errorf("pre-consent initial canvas dark=%v is %v, want %v", dark, got, p)
		}
	}
}
