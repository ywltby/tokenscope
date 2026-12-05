package views

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestRootStalledBootOffersRetry(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	g := privacy.NewGate(privacy.Options[Business]{SettingsPath: path})
	v := NewRoot(RootOptions{Gate: g, Context: t.Context()})
	tt := ui.NewTesterWith(v.Render, 980, 620, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
	tt.SetLocale("en")
	present(t, tt, "Checking privacy settings…")
	absent(t, tt, "Check again")
	tt.Advance(privacy.BootstrapSlowTime)
	present(t, tt, "Check again")
	click(t, tt, "Check again")
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("Accept and continue"); return ok })
	absent(t, tt, "Usage summary")
}
