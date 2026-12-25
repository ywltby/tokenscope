package controller

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

type settingsReadResult struct {
	value settings.Settings
	err   error
}

type settingsTestWrite struct {
	next     settings.Settings
	complete chan error
}

type settingsStoreProbe struct {
	mu     sync.Mutex
	value  settings.Settings
	reads  chan chan settingsReadResult
	writes chan settingsTestWrite
	stop   chan struct{}
}

func newSettingsStoreProbe(t *testing.T) *settingsStoreProbe {
	t.Helper()
	p := &settingsStoreProbe{
		value: settings.Default(), reads: make(chan chan settingsReadResult),
		writes: make(chan settingsTestWrite), stop: make(chan struct{}),
	}
	t.Cleanup(func() { close(p.stop) })
	return p
}

func (p *settingsStoreProbe) load() (settings.Settings, error) {
	reply := make(chan settingsReadResult, 1)
	select {
	case p.reads <- reply:
	case <-p.stop:
		return settings.Settings{}, errors.New("test stopped")
	}
	select {
	case result := <-reply:
		return result.value, result.err
	case <-p.stop:
		return settings.Settings{}, errors.New("test stopped")
	}
}

func (p *settingsStoreProbe) save(mutate func(*settings.Settings) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := p.value
	if err := mutate(&next); err != nil {
		return err
	}
	reply := make(chan error, 1)
	select {
	case p.writes <- settingsTestWrite{next, reply}:
	case <-p.stop:
		return errors.New("test stopped")
	}
	select {
	case err := <-reply:
		if err == nil {
			p.value = next
		}
		return err
	case <-p.stop:
		return errors.New("test stopped")
	}
}

func settingsReceive[T any](t *testing.T, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for settings")
		var zero T
		return zero
	}
}

func testSettings(t *testing.T) (*SettingsController, *settingsStoreProbe) {
	t.Helper()
	p := newSettingsStoreProbe(t)
	return NewSettingsController(SettingsDeps{Load: p.load, Save: p.save}), p
}

func settleSettings(t *testing.T, c *SettingsController, p *settingsStoreProbe, value settings.Settings, err error) {
	t.Helper()
	done := c.Refresh()
	settingsReceive(t, p.reads) <- settingsReadResult{value, err}
	settingsReceive(t, done)
}

func TestSettingsSavedSettingsSurviveDelayedRead(t *testing.T) {
	for _, test := range []struct {
		name  string
		save  func(*SettingsController) <-chan struct{}
		check func(*testing.T, SettingsSnapshot, settings.Settings)
	}{
		{"close action", func(c *SettingsController) <-chan struct{} { return c.SetCloseAction(CloseQuit) },
			func(t *testing.T, s SettingsSnapshot, written settings.Settings) {
				if s.CloseAction.Value != CloseQuit || !s.CloseAction.Known || written.CloseAction == nil || *written.CloseAction != "quit" || s.PriceAutoSync.Value != false {
					t.Fatalf("stale close action replaced a save or suppressed fresh auto-sync: %+v", s)
				}
			}},
		{"price auto-sync", func(c *SettingsController) <-chan struct{} { return c.SetPriceAutoSync(false) },
			func(t *testing.T, s SettingsSnapshot, written settings.Settings) {
				if s.PriceAutoSync.Value || !s.PriceAutoSync.Known || written.PriceAutoSync || s.CloseAction.Value != CloseMinimize {
					t.Fatalf("stale auto-sync replaced a save or suppressed fresh close action: %+v", s)
				}
			}},
		{"source switch", func(c *SettingsController) <-chan struct{} { return c.SetSourceEnabled(model.ClaudeCode, false) },
			func(t *testing.T, s SettingsSnapshot, written settings.Settings) {
				if s.Sources[model.ClaudeCode].Enabled.Value || written.SourceConfig(model.ClaudeCode).Enabled ||
					!s.Sources[model.ClaudeCode].HasLegacyCustom || s.Sources[model.Codex].Enabled.Value ||
					len(written.SourceConfig(model.ClaudeCode).AdditionalPaths) != 1 {
					t.Fatalf("source switch replaced by stale data, or other source fields lost: snapshot=%+v written=%+v", s.Sources, written.Sources)
				}
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, p := testSettings(t)
			lang := "en"
			legacy := settings.DefaultSourceConfig()
			legacy.AdditionalPaths = []settings.AdditionalSourcePath{{Path: "synthetic-custom", Enabled: true}}
			p.value.Language, p.value.Sources.Claude = &lang, &legacy
			settleSettings(t, c, p, settings.Default(), nil)
			refresh := c.Refresh()
			stale := settingsReceive(t, p.reads)
			saveDone := test.save(c)
			write := settingsReceive(t, p.writes)
			if write.next.Language == nil || *write.next.Language != lang {
				t.Fatalf("transaction overwrote unrelated newest setting: %+v", write.next)
			}
			write.complete <- nil
			settingsReceive(t, saveDone)
			minimize := "minimize"
			staleValue := settings.Settings{
				CloseAction: &minimize, PriceAutoSync: test.name == "price auto-sync",
				Sources: settings.AgentSources{
					Claude: &legacy, Codex: &settings.SourceConfig{Enabled: false, AutoDiscover: true},
				},
			}
			stale <- settingsReadResult{value: staleValue}
			settingsReceive(t, refresh)
			test.check(t, c.Snapshot(), write.next)
		})
	}
}

func TestSettingsLateFailedReadDoesNotDowngradeSaved(t *testing.T) {
	c, p := testSettings(t)
	settleSettings(t, c, p, settings.Default(), nil)
	refresh := c.Refresh()
	stale := settingsReceive(t, p.reads)
	done := c.SetCloseAction(CloseQuit)
	settingsReceive(t, p.writes).complete <- nil
	settingsReceive(t, done)
	stale <- settingsReadResult{err: errors.New("delayed stale rejection")}
	settingsReceive(t, refresh)
	if got := c.Snapshot(); got.ReadError != nil || !got.CloseAction.Known || got.CloseAction.Value != CloseQuit ||
		!got.PriceAutoSync.Known || !got.PriceAutoSync.Value || !got.Sources[model.ClaudeCode].Enabled.Known {
		t.Fatalf("late error downgraded usable settings: %+v", got)
	}
}

func TestSettingsCloseActionWriteFailureRollsBackToConfirmed(t *testing.T) {
	c, p := testSettings(t)
	quit := "quit"
	p.value.CloseAction = &quit
	settleSettings(t, c, p, p.value, nil)
	done := c.SetCloseAction(CloseMinimize)
	first := settingsReceive(t, p.writes)
	if !c.Snapshot().CloseAction.Saving || !c.Snapshot().CloseAction.Known {
		t.Fatalf("write should be visibly pending without losing confirmation: %+v", c.Snapshot())
	}
	c.SetCloseAction(CloseQuit)
	last := c.SetCloseAction(CloseAsk)
	if last != done || c.Snapshot().CloseAction.Value != CloseAsk {
		t.Fatalf("multiple selections must be coalesced into the latest waiting value: %+v", c.Snapshot())
	}
	first.complete <- nil
	second := settingsReceive(t, p.writes)
	if first.next.CloseAction == nil || *first.next.CloseAction != "minimize" || second.next.CloseAction != nil {
		t.Fatalf("writes should be serialized as minimize, ask: %v, %v", first.next.CloseAction, second.next.CloseAction)
	}
	want := errors.New("synthetic close action failure")
	second.complete <- want
	settingsReceive(t, done)
	got := c.Snapshot().CloseAction
	if got.Value != CloseMinimize || !got.Known || got.Saving || !errors.Is(got.Err, want) {
		t.Fatalf("must roll back to the last successfully persisted action and show reason: %+v", got)
	}
}

func TestSettingsRetryRestoresAllDependentControls(t *testing.T) {
	c, p := testSettings(t)
	want := errors.New("synthetic settings read failure")
	settleSettings(t, c, p, settings.Settings{}, want)
	got := c.Snapshot()
	if !errors.Is(got.ReadError, want) || got.CloseAction.Known || got.PriceAutoSync.Known ||
		len(got.Sources) != len(model.AgentKinds()) || !got.Sources[model.ClaudeCode].Enabled.Value || got.Sources[model.ClaudeCode].Enabled.Known {
		t.Fatalf("first failure must leave controls unknown without hiding sources: %+v", got)
	}
	if c.SetCloseAction(CloseQuit) != nil || c.SetPriceAutoSync(false) != nil || c.SetSourceEnabled(model.ClaudeCode, false) != nil {
		t.Fatal("unknown controls can attempt to write guesses")
	}

	quit := "quit"
	interval := uint32(30)
	settleSettings(t, c, p, settings.Settings{
		CloseAction: &quit, PriceAutoSync: true, CollectIntervalSecs: &interval,
		Sources: settings.AgentSources{Codex: &settings.SourceConfig{Enabled: false, AutoDiscover: false}},
	}, nil)
	got = c.Snapshot()
	if got.ReadError != nil || !got.CloseAction.Known || got.CloseAction.Value != CloseQuit || !got.PriceAutoSync.Known ||
		!got.PriceAutoSync.Value || got.CollectInterval.Value != interval || len(got.Sources) != len(model.AgentKinds()) ||
		!got.Sources[model.ClaudeCode].Enabled.Known || !got.Sources[model.ClaudeCode].Enabled.Value ||
		!got.Sources[model.Codex].Enabled.Known || got.Sources[model.Codex].Enabled.Value || !got.Sources[model.Codex].HasLegacyCustom {
		t.Fatalf("one retry must restore all settings-dependent controls: %+v", got)
	}

	settleSettings(t, c, p, settings.Settings{}, want)
	got = c.Snapshot()
	if got.CloseAction.Known || got.PriceAutoSync.Known || !got.Sources[model.Codex].Enabled.Known || got.Sources[model.Codex].Enabled.Value {
		t.Fatalf("a later read failure must leave the prior source controls usable: %+v", got)
	}
}

func TestSettingsRefreshCoalescesAndInvalidatesOutsideLock(t *testing.T) {
	p := newSettingsStoreProbe(t)
	var c *SettingsController
	changes := make(chan SettingsSnapshot, 16)
	c = NewSettingsController(SettingsDeps{Load: p.load, Save: p.save, Invalidate: func() { changes <- c.Snapshot() }})
	done := c.Refresh()
	first := settingsReceive(t, p.reads)
	if got := settingsReceive(t, changes); !got.Loading {
		t.Fatalf("load start not published: %+v", got)
	}
	for range 4 {
		if c.Refresh() != done {
			t.Fatal("repeated reload should join the same cycle")
		}
	}
	first <- settingsReadResult{value: settings.Default()}
	second := settingsReceive(t, p.reads)
	second <- settingsReadResult{value: settings.Settings{PriceAutoSync: false}}
	settingsReceive(t, done)
	if got := c.Snapshot(); got.Loading || !got.PriceAutoSync.Known || got.PriceAutoSync.Value {
		t.Fatalf("cycle not drained to coalesced refresh: %+v", got)
	}
}
