package views

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

func TestDashboardShowsTheExactSmallTokenTotal(t *testing.T) {
	b, _ := testUsage(t)
	tt := newViewTester(readyRoot(t, b).Render, 980, 620)
	tt.SetLocale("en")
	present(t, tt, "Total tokens")
	present(t, tt, "168")
}

func TestSettingsReusesInitialSnapshotAndRefreshesOnReturn(t *testing.T) {
	var calls atomic.Int32
	c := controller.NewSettingsController(controller.SettingsDeps{
		Load: func() (settings.Settings, error) { calls.Add(1); return settings.Settings{}, nil },
		Save: func(func(*settings.Settings) error) error { return nil },
	})
	<-c.Refresh()
	v := readyRoot(t, &Business{Settings: c})
	tt := newViewTester(v.Render, 980, 620)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	if n := calls.Load(); n != 1 {
		t.Fatalf("first visit reloaded prefetched settings: %d", n)
	}
	click(t, tt, "Summary")
	click(t, tt, "Settings")
	end := time.Now().Add(time.Second)
	for calls.Load() < 2 && time.Now().Before(end) {
		time.Sleep(time.Millisecond)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("return visit called settings read %d times, want 2", n)
	}
}
