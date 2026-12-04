package dialogs

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func TestCloseConfirmRemembersOnlyExplicitChoice(t *testing.T) {
	open := true
	var got controller.CloseAction
	var remember bool
	tt := ui.NewTester(func(c *ui.Context) {
		CloseConfirm(c, theme.Palette(false), locales.In("en"), &open, func(a controller.CloseAction, r bool) { got, remember = a, r })
	}, 620, 480)
	if err := tt.Click("Remember this choice"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("Minimize to tray"); err != nil {
		t.Fatal(err)
	}
	if open || got != controller.CloseMinimize || !remember {
		t.Fatalf("open=%v action=%v remember=%v", open, got, remember)
	}
}
