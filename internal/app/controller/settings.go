package controller

import (
	"strings"
	"sync"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/netproxy"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

// SettingsDeps provides the settings operations after business consent. Save
// must apply the mutator atomically to the latest persisted settings, as
// settings.Update does. Invalidate may be called from any goroutine and must
// not block. It may freely call Snapshot.
type SettingsDeps struct {
	ResetSource func(model.AgentKind) error
	Load        func() (settings.Settings, error)
	Save        func(func(*settings.Settings) error) error
	Invalidate  func()
}

type CloseAction string

const (
	CloseAsk      CloseAction = "ask"
	CloseMinimize CloseAction = "minimize"
	CloseQuit     CloseAction = "quit"
)

// SettingState carries the visible value and whether a control is usable. A
// value that isn't known is for display only and can't be persisted.
type SettingState[T any] struct {
	Value  T
	Known  bool
	Saving bool
	Err    error
}

type SourceSettingState struct {
	Enabled         SettingState[bool]
	HasLegacyCustom bool
	Resetting       bool
	ResetError      error
}

// SettingsSnapshot can be used after the controller lock is released. Source
// entries are copied, not backed by mutable controller state.
type SettingsSnapshot struct {
	Loading                   bool
	ReadError                 error
	CloseAction               SettingState[CloseAction]
	PriceAutoSync             SettingState[bool]
	Proxy                     SettingState[netproxy.Config]
	CollectInterval           SettingState[uint32]
	Sources                   map[model.AgentKind]SourceSettingState
	Theme, Language, Timezone SettingState[string]
	TokenColors               SettingState[[4]string]
	ViewFilters               *settings.ViewFilters
}

type settingField[T any] struct {
	state      SettingState[T]
	settled    T
	revision   uint64
	pending    *T
	savingDone chan struct{}
}

func (f *settingField[T]) adopt(value T, revision uint64) {
	if f.revision == revision && !f.state.Saving {
		f.state.Value, f.state.Known = value, true
		f.settled = value
	}
}

type sourceSetting struct {
	enabled         settingField[bool]
	hasLegacyCustom bool
	resetDone       chan struct{}
	resetError      error
	resetRevision   uint64
}

type settingsReadFence struct {
	epoch, closeAction, priceAutoSync, proxy   uint64
	sources                                    map[model.AgentKind][2]uint64
	theme, language, timezone, colors, filters uint64
	interval                                   intervalReadFence
}

type intervalReadFence struct {
	revision, sequence uint64
	duringSave         bool
}

type SettingsController struct {
	deps SettingsDeps
	mu   sync.Mutex

	epoch                     uint64
	readDone                  chan struct{}
	readAgain                 bool
	readError                 error
	closeAction               settingField[CloseAction]
	autoSync                  settingField[bool]
	proxy                     settingField[netproxy.Config]
	interval                  settingField[uint32]
	intervalReadSequence      uint64
	intervalLastRead          uint64
	intervalPendingReads      map[uint64]struct{}
	intervalReadOverlap       bool
	sources                   map[model.AgentKind]*sourceSetting
	theme, language, timezone settingField[string]
	colors                    settingField[[4]string]
	filters                   settingField[*settings.ViewFilters]
}

func NewSettingsController(deps SettingsDeps) *SettingsController {
	if deps.Load == nil || deps.Save == nil {
		panic("controller: settings load and save are required")
	}
	c := &SettingsController{
		deps:        deps,
		closeAction: settingField[CloseAction]{state: SettingState[CloseAction]{Value: CloseAsk}, settled: CloseAsk},
		interval: settingField[uint32]{
			state:   SettingState[uint32]{Value: settings.DefaultCollectIntervalSecs, Known: true},
			settled: settings.DefaultCollectIntervalSecs,
		},
		sources: make(map[model.AgentKind]*sourceSetting, len(model.AgentKinds())),
	}
	for _, agent := range model.AgentKinds() {
		enabled := settings.DefaultSourceConfigFor(agent).Enabled
		source := &sourceSetting{enabled: settingField[bool]{state: SettingState[bool]{Value: enabled}, settled: enabled}}
		c.sources[agent] = source
	}
	return c
}

func (c *SettingsController) Snapshot() SettingsSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := SettingsSnapshot{
		Loading: c.readDone != nil, ReadError: c.readError,
		CloseAction: c.closeAction.state, PriceAutoSync: c.autoSync.state, Proxy: c.proxy.state,
		Theme: c.theme.state, Language: c.language.state, Timezone: c.timezone.state, TokenColors: c.colors.state, ViewFilters: cloneViewFilters(c.filters.state.Value),
		CollectInterval: c.interval.state, Sources: make(map[model.AgentKind]SourceSettingState, len(c.sources)),
	}
	for agent, source := range c.sources {
		s.Sources[agent] = SourceSettingState{Enabled: source.enabled.state, HasLegacyCustom: source.hasLegacyCustom, Resetting: source.resetDone != nil, ResetError: source.resetError}
	}
	return s
}

// Refresh starts a settings read (or retries it) on a worker. Requests made
// while it runs ask for one more read and join the same completion channel.
func (c *SettingsController) Refresh() <-chan struct{} {
	c.mu.Lock()
	if c.readDone != nil {
		c.readAgain = true
		done := c.readDone
		c.mu.Unlock()
		return done
	}
	done := make(chan struct{})
	c.readDone = done
	fence := c.readFenceLocked()
	c.mu.Unlock()
	c.invalidate()
	go c.refresh(done, fence)
	return done
}

func (c *SettingsController) readFenceLocked() settingsReadFence {
	fence := settingsReadFence{
		epoch: c.epoch, closeAction: c.closeAction.revision, priceAutoSync: c.autoSync.revision, proxy: c.proxy.revision,
		theme: c.theme.revision, language: c.language.revision, timezone: c.timezone.revision, colors: c.colors.revision, filters: c.filters.revision,
		interval: c.beginIntervalReadLocked(), sources: make(map[model.AgentKind][2]uint64, len(c.sources)),
	}
	for agent, source := range c.sources {
		fence.sources[agent] = [2]uint64{source.enabled.revision, source.resetRevision}
	}
	return fence
}

func (c *SettingsController) refresh(done chan struct{}, fence settingsReadFence) {
	defer close(done)
	for {
		value, err := c.deps.Load()
		c.mu.Lock()
		delete(c.intervalPendingReads, fence.interval.sequence)
		if err == nil {
			c.adoptSettingsLocked(value, fence)
		} else if c.epoch == fence.epoch {
			// A failed stale read may not turn usable settings into guesses.
			// Keep source switches previously confirmed by a successful read.
			c.readError = err
			c.closeAction.state.Known = false
			c.autoSync.state.Known = false
			c.proxy.state.Known = false
		}
		again := c.readAgain
		c.readAgain = false
		if again {
			fence = c.readFenceLocked()
		} else {
			c.readDone = nil
		}
		c.mu.Unlock()
		c.invalidate()
		if !again {
			return
		}
	}
}

func (c *SettingsController) adoptSettingsLocked(value settings.Settings, fence settingsReadFence) {
	c.readError = nil
	action := CloseAsk
	if value.CloseAction != nil {
		action = CloseAction(*value.CloseAction)
	}
	c.closeAction.adopt(action, fence.closeAction)
	c.autoSync.adopt(value.PriceAutoSync, fence.priceAutoSync)
	c.proxy.adopt(value.Proxy, fence.proxy)
	c.adoptPreferences(value, fence)
	c.adoptIntervalLocked(value, fence.interval, false)
	for agent, source := range c.sources {
		config := value.SourceConfig(agent)
		source.enabled.adopt(config.Enabled, fence.sources[agent][0])
		if source.resetRevision == fence.sources[agent][1] && source.resetDone == nil {
			source.hasLegacyCustom = !config.AutoDiscover || len(config.ExcludedAutoPaths) != 0 ||
				len(config.AdditionalPaths) != 0 || (config.Dir != nil && strings.TrimSpace(*config.Dir) != "")
		}
	}
}

// Interval reads have their own order because failure recovery must not wait
// for an older settings request. Only reads that did not cross a write may
// replace the visible value and the next save's rollback baseline.
func (c *SettingsController) beginIntervalReadLocked() intervalReadFence {
	c.intervalReadSequence++
	if c.intervalPendingReads == nil {
		c.intervalPendingReads = make(map[uint64]struct{})
	}
	c.intervalPendingReads[c.intervalReadSequence] = struct{}{}
	if c.interval.state.Saving {
		c.intervalReadOverlap = true
	}
	return intervalReadFence{c.interval.revision, c.intervalReadSequence, c.interval.state.Saving}
}

func (c *SettingsController) adoptIntervalLocked(value settings.Settings, fence intervalReadFence, preserveError bool) {
	if fence.duringSave || fence.revision != c.interval.revision || c.interval.state.Saving || fence.sequence <= c.intervalLastRead {
		return
	}
	c.intervalLastRead = fence.sequence
	for sequence := range c.intervalPendingReads {
		if sequence < fence.sequence {
			delete(c.intervalPendingReads, sequence)
		}
	}
	interval, _ := settings.ResolveCollectIntervalSecs(value.CollectIntervalSecs)
	c.interval.adopt(interval, fence.revision)
	if !preserveError {
		c.interval.state.Err = nil
	}
}

func (c *SettingsController) recoverInterval(fence intervalReadFence) {
	value, err := c.deps.Load()
	c.mu.Lock()
	delete(c.intervalPendingReads, fence.sequence)
	if err == nil {
		c.adoptIntervalLocked(value, fence, true)
	}
	// A failed recovery keeps the original save error and never retries itself.
	c.mu.Unlock()
	c.invalidate()
}

func (c *SettingsController) invalidate() {
	if c.deps.Invalidate != nil {
		c.deps.Invalidate()
	}
}

// SetCloseAction persists a known setting. Subsequent selections queue only
// the latest intent. A failed write drops the queue and restores the last
// confirmed action. A nil completion channel means nothing was accepted.
func (c *SettingsController) SetCloseAction(action CloseAction) <-chan struct{} {
	switch action {
	case CloseAsk, CloseMinimize, CloseQuit:
	default:
		return nil
	}
	return beginSettingWrite(c, &c.closeAction, action, writeOptions{queue: true, discardAfterFailure: true},
		func(s *settings.Settings, next CloseAction) {
			s.CloseAction = nil
			if next != CloseAsk {
				value := string(next)
				s.CloseAction = &value
			}
		})
}

func (c *SettingsController) SetProxy(config netproxy.Config) <-chan struct{} {
	next, err := config.Normalized()
	if err != nil {
		return nil
	}
	return beginSettingWrite(c, &c.proxy, next, writeOptions{}, func(s *settings.Settings, v netproxy.Config) { s.Proxy = v })
}

func (c *SettingsController) SetPriceAutoSync(enabled bool) <-chan struct{} {
	return beginSettingWrite(c, &c.autoSync, enabled, writeOptions{}, func(s *settings.Settings, next bool) {
		s.PriceAutoSync = next
	})
}

func (c *SettingsController) SetCollectInterval(seconds uint32) <-chan struct{} {
	if settings.ValidateCollectIntervalSecs(seconds) != nil {
		return nil
	}
	return beginSettingWrite(c, &c.interval, seconds, writeOptions{queue: true, optimistic: true, skipSettled: true, interval: true},
		func(s *settings.Settings, next uint32) { s.CollectIntervalSecs = &next })
}

func (c *SettingsController) SetSourceEnabled(agent model.AgentKind, enabled bool) <-chan struct{} {
	source := c.sources[agent]
	if source == nil {
		return nil
	}
	return beginSettingWrite(c, &source.enabled, enabled, writeOptions{optimistic: true},
		func(s *settings.Settings, next bool) {
			config := s.SourceConfig(agent)
			config.Enabled = next
			switch agent {
			case model.ClaudeCode:
				s.Sources.Claude = &config
			case model.Codex:
				s.Sources.Codex = &config
			case model.WorkBuddy:
				s.Sources.WorkBuddy = &config
			case model.WorkBuddyAI:
				s.Sources.WorkBuddyAI = &config
			case model.AntigravityCLI:
				s.Sources.AntigravityCLI = &config
			case model.AntigravityIDE:
				s.Sources.AntigravityIDE = &config
			case model.CodeBuddyCLI:
				s.Sources.CodeBuddyCLI = &config
			case model.ZCode:
				s.Sources.ZCode = &config
			case model.DeepSeekHarness:
				s.Sources.DeepSeekHarness = &config
			case model.MiMo:
				s.Sources.MiMo = &config
			case model.Qoder:
				s.Sources.Qoder = &config
			case model.QoderCN:
				s.Sources.QoderCN = &config
			case model.OpenCode:
				s.Sources.OpenCode = &config
			}
		})
}

type writeOptions struct {
	queue, discardAfterFailure, optimistic, skipSettled bool
	interval                                            bool
}

func beginSettingWrite[T comparable](c *SettingsController, f *settingField[T], target T, opts writeOptions, mutate func(*settings.Settings, T)) <-chan struct{} {
	c.mu.Lock()
	if !f.state.Known {
		c.mu.Unlock()
		return nil
	}
	if f.state.Saving {
		if !opts.queue {
			c.mu.Unlock()
			return nil
		}
		f.pending, f.state.Value = &target, target
		done := f.savingDone
		c.mu.Unlock()
		c.invalidate()
		return done
	}
	// Reselecting an idle interval is not a new write intent: leave pending
	// reads and the last save error intact.
	if opts.interval && target == f.state.Value {
		c.mu.Unlock()
		return nil
	}
	if opts.interval {
		c.intervalReadOverlap = len(c.intervalPendingReads) != 0
	}
	c.epoch++
	f.revision = c.epoch
	done := make(chan struct{})
	f.savingDone, f.state.Saving, f.state.Err = done, true, nil
	if opts.optimistic {
		f.state.Value = target
	}
	settled := f.settled
	c.mu.Unlock()
	c.invalidate()
	go drainSettingWrites(c, f, target, settled, opts, mutate, done)
	return done
}

func drainSettingWrites[T comparable](c *SettingsController, f *settingField[T], target, settled T, opts writeOptions, mutate func(*settings.Settings, T), done chan struct{}) {
	defer close(done)
	previousFailed := false
	for {
		c.mu.Lock()
		forceSave := opts.interval && previousFailed && c.intervalReadOverlap
		var err error
		if !opts.skipSettled || target != settled || forceSave {
			c.mu.Unlock()
			err = c.deps.Save(func(s *settings.Settings) error {
				mutate(s, target)
				return nil
			})
			c.mu.Lock()
		}
		// A skipped write and its state transition are one locked decision.
		// A read may overlap a real save, but cannot make the rollback
		// baseline stale after we decide to skip and before clearing errors.
		if err == nil {
			settled = target
			f.settled, f.state.Known = settled, true
		}
		f.state.Err = err
		previousFailed = err != nil
		if f.pending == nil || (err != nil && opts.discardAfterFailure) {
			c.epoch++
			f.revision = c.epoch
			f.pending, f.savingDone, f.state.Saving, f.state.Value = nil, nil, false, settled
			var recovery *intervalReadFence
			if opts.interval {
				if err != nil && c.intervalReadOverlap {
					fence := c.beginIntervalReadLocked()
					recovery = &fence
				}
				c.intervalReadOverlap = false
			}
			c.mu.Unlock()
			c.invalidate()
			if recovery != nil {
				go c.recoverInterval(*recovery)
			}
			return
		}
		target, f.pending = *f.pending, nil
		c.mu.Unlock()
		c.invalidate()
	}
}
