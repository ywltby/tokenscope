package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/shell/tray"
	"github.com/ywltby/tokenscope/internal/shell/windowstate"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/internal/ui/views"
)

func main() {
	cfg, err := validateAcceptanceEntry()
	if err != nil {
		fmt.Fprintln(os.Stderr, "acceptance preflight:", err)
		os.Exit(2)
	}
	if err := configureAcceptance(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "acceptance preflight:", err)
		os.Exit(2)
	}
	paths, err := resolveAppPaths(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := runDesktop(paths); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runDesktop(p appPaths) error {
	mygo.App.SetName("TokenScope")
	if mygo.App.Version() == "" {
		// Plain Go dev and acceptance builds have no packaged MyGo metadata.
		version, err := tokenscope.Version()
		if err != nil {
			return fmt.Errorf("read application version: %w", err)
		}
		mygo.App.SetVersion(version)
	}
	// MyGo opens its crash file eagerly in App.Run. An existing executable
	// cannot be a directory, so this override leaves its crash output on
	// stderr and never creates a file before the privacy gate.
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	mygo.App.SetPath(mygo.PathLogs, exe)
	mygo.App.SetPath(mygo.PathUserData, filepath.Join(p.dir, "mygo"))
	mygo.App.SetPath(mygo.PathCache, filepath.Join(p.dir, "mygo-cache"))
	if p.cfg != nil {
		mygo.App.SetPath(mygo.PathTemp, p.cfg.Root)
	}
	// settings.toml is the only persisted language preference. MyGo's
	// per-run language mode avoids consulting or writing its separate file.
	if os.Getenv("MYGO_LOCALE") == "" {
		if err := os.Setenv("MYGO_LOCALE", "zh-Hans"); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe, err := readDesktopProbe()
	if err != nil {
		return err
	}
	h := &desktop{ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), probe: probe}
	release, owner, err := requestInstance(p.cfg, h.show)
	if err != nil || !owner {
		return err
	}
	defer release()
	h.gate = privacy.NewGate(privacy.Options[views.Business]{SettingsPath: p.settings, CheckSettingsPath: probe.consentRead(ctx, p.checkSettings), Invalidate: h.invalidate,
		Initialize: func(ctx context.Context) (*views.Business, error) {
			h.initializeMu.Lock()
			defer h.initializeMu.Unlock()
			r, err := initializeRuntime(ctx, p, h.invalidate)
			if err != nil {
				return nil, err
			}
			h.runtime.Store(r)
			return &r.business, nil
		},
	})
	h.root = views.NewRoot(views.RootOptions{
		Context: ctx, Gate: h.gate, Version: mygo.App.Version, OnQuit: h.quit,
		OnTheme:    h.setTheme,
		OnLanguage: mygo.App.SetLocale, CloseError: func() error { return h.closeError }, OnCloseChoice: func(a controller.CloseAction, remember bool) { h.closeError = nil; h.close.choose(a, remember) },
	})
	h.close = closeFlow{
		ready: h.ready, promptOpen: h.root.ClosePromptOpen,
		prompt: func() { h.root.ShowClosePrompt(); h.invalidate() },
		read: func() controller.CloseAction {
			r := h.runtime.Load()
			if r == nil {
				return controller.CloseAsk
			}
			s := r.business.Settings.Snapshot().CloseAction
			if s.Known && !s.Saving {
				return s.Value
			}
			return controller.CloseAsk
		},
		apply: func(action controller.CloseAction) {
			switch action {
			case controller.CloseMinimize:
				h.hide()
			case controller.CloseQuit:
				h.quit()
			}
		},
		save: h.saveCloseAction,
		failed: func(err error) {
			h.closeError = err
			if r := h.runtime.Load(); r != nil {
				go r.diagnose("close action", err.Error())
			}
		},
	}
	mygo.App.WhenReady(func() { h.openWindow() })
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		if h.quitting {
			return
		}
		if e.SessionEnding {
			h.prepareExit()
			if r := h.runtime.Load(); r != nil && h.finalState != nil {
				r.persistState(h.sequence, *h.finalState)
				h.finalState = nil
			}
			return
		}
		e.PreventDefault()
		h.requestClose()
	})
	err = mygo.App.Run()
	cancel()
	h.initializeMu.Lock()
	defer h.initializeMu.Unlock()
	h.stateWrites.Wait()
	if r := h.runtime.Load(); r != nil {
		if h.finalState != nil {
			r.persistState(h.sequence, *h.finalState)
		}
		r.close()
	}
	return err
}

type desktop struct {
	ctx          context.Context
	cancel       context.CancelFunc
	initializeMu sync.Mutex
	gate         *privacy.Gate[views.Business]
	root         *views.RootView
	runtime      atomic.Pointer[businessRuntime]
	services     atomic.Pointer[ui.Services]
	wake         chan struct{}
	activated    atomic.Bool
	probe        desktopProbe

	// Native window and dialog state belongs to the main thread.
	win                   *mygo.Window
	tray                  *tray.Tray
	close                 closeFlow
	closeError            error
	quitting              bool
	raisePending          bool
	lastState, finalState *windowstate.State
	sequence              uint64
	stateSaveTimer        *time.Timer
	stateWrites           sync.WaitGroup
}

func nativeWindowOptions(dark bool) mygo.WindowOptions {
	return mygo.WindowOptions{Title: "TokenScope", Width: 1280, Height: 820, MinWidth: 980, MinHeight: 620,
		UseContentSize: true, BackgroundColor: canvasHex(dark)}
}
func canvasHex(dark bool) string {
	c := theme.Palette(dark).Canvas
	return fmt.Sprintf("#%02X%02X%02X", c.R, c.G, c.B)
}

func (h *desktop) openWindow() {
	dark := mygo.Theme.IsDark()
	opts := nativeWindowOptions(dark)
	opts.Content = ui.View(func(c *ui.Context) {
		h.probe.apply(c)
		if h.services.Load() == nil {
			s := c.Services()
			h.services.Store(&s)
		}
		if h.ready() && h.probe.render(c) {
			return
		}
		h.root.Render(c)
	})
	h.win = mygo.NewWindow(opts)
	h.applyAppearance(dark)
	if h.raisePending {
		h.raisePending = false
		h.show()
	}
	mygo.Theme.OnUpdated(func() { h.applyAppearance(mygo.Theme.IsDark()) })
	h.win.OnClose(func(e *mygo.CloseEvent) {
		if h.quitting {
			return
		}
		e.PreventDefault()
		h.requestClose()
	})
	h.win.OnShow(h.visibility)
	h.win.OnHide(h.visibility)
	h.win.OnMinimize(h.visibility)
	h.win.OnRestore(h.visibility)
	h.win.OnFocus(h.visibility)
	h.win.OnMove(h.capture)
	h.win.OnResize(h.capture)
	h.win.OnMaximize(h.capture)
	h.win.OnUnmaximize(h.capture)
	go h.awaitReady()
	h.root.StartBootstrap()
}

func (h *desktop) setTheme(value string) (dark bool) {
	mygo.RunOnMain(func() {
		// Root calls this only after the privacy gate has mounted business.
		// Apply the source on the UI thread before resolving "system".
		mygo.Theme.SetSource(mygo.ThemeSource(value))
		switch value {
		case "dark":
			dark = true
		case "light":
			dark = false
		default:
			dark = mygo.Theme.IsDark()
		}
		h.applyAppearance(dark)
	})
	return dark
}

func (h *desktop) applyAppearance(dark bool) {
	if h.win != nil && !h.win.IsDestroyed() {
		_ = h.win.SetBackgroundColor(canvasHex(dark))
		syncNativeFrame(h.win, dark)
	}
}

func (h *desktop) invalidate() {
	if s := h.services.Load(); s != nil {
		s.Invalidate()
	}
	if !h.activated.Load() {
		signal(h.wake)
	}
}

func (h *desktop) requestClose() {
	if !h.root.ClosePromptOpen() && !h.close.writing {
		h.closeError = nil
	}
	h.close.request()
}

func (h *desktop) ready() bool { _, err := h.gate.RequireBusiness(); return err == nil }

func (h *desktop) awaitReady() {
	for !h.activated.Load() {
		select {
		case <-h.ctx.Done():
			return
		case <-h.wake:
			if h.ready() {
				mygo.RunOnMain(h.attachRuntime)
			}
		}
	}
}

func (h *desktop) attachRuntime() {
	if h.quitting || !h.ready() || h.activated.Swap(true) {
		return
	}
	r := h.runtime.Load()
	if r.restored != nil {
		windowstate.Restore(h.win, *r.restored)
	}
	h.capture()
	// The original Windows API does not surface async NIM_ADD refusal.
	// The tray adapter reports its post-creation verification separately.
	var err error
	h.tray, err = tray.New(tray.Options{
		Show: h.show, Quit: h.quit, Refresh: func() {
			r.business.Resources.ReadSourceStatus()
			if !h.win.IsVisible() || h.win.IsMinimized() {
				h.show()
			}
			r.business.Dashboard.Refresh(controller.RefreshManual)
		},
		Diagnostic: func(state, detail string) {
			if detail != "" {
				go func() { r.diagnose("tray "+state, detail); h.invalidate() }()
			}
		},
	})
	if err != nil {
		go func() { r.diagnose("tray", err.Error()); h.invalidate() }()
	}
	h.visibility()
	r.start()
}

func (h *desktop) visibility() {
	if r := h.runtime.Load(); r != nil && h.ready() {
		shown := h.win.IsVisible() && !h.win.IsMinimized()
		r.business.Dashboard.SetHostVisible(shown)
		if shown {
			signal(r.clockWake)
		}
	}
}

func (h *desktop) show() {
	if h.quitting {
		return
	}
	if h.win == nil {
		h.raisePending = true
		return
	}
	if h.win.IsMinimized() {
		h.win.Restore()
	}
	h.win.Show()
	h.win.Focus()
	h.visibility()
}

func (h *desktop) capture() {
	if !h.ready() || h.win == nil || h.win.IsDestroyed() {
		return
	}
	if s, ok := windowstate.Capture(h.win, h.lastState); ok && (h.lastState == nil || s != *h.lastState) {
		h.lastState = &s
		if h.stateSaveTimer == nil {
			h.stateSaveTimer = time.AfterFunc(time.Second, func() {
				mygo.RunOnMain(func() {
					h.stateSaveTimer = nil
					if !h.quitting {
						h.persistWindowSoon()
					}
				})
			})
		}
	}
}

func (h *desktop) persistWindowSoon() {
	if r, s := h.runtime.Load(), h.lastState; r != nil && s != nil && h.ready() {
		h.sequence++
		seq, state := h.sequence, *s
		h.stateWrites.Go(func() { r.persistState(seq, state) })
	}
}

func (h *desktop) hide() {
	h.capture()
	h.persistWindowSoon()
	if h.tray != nil && h.tray.CanHide() {
		h.win.Hide()
	} else {
		h.win.Minimize()
	}
	h.visibility()
}

func (h *desktop) prepareExit() {
	if h.quitting {
		return
	}
	h.capture()
	if h.ready() && h.lastState != nil {
		h.finalState = h.lastState
		h.sequence++
	}
	h.quitting = true
	if h.stateSaveTimer != nil {
		h.stateSaveTimer.Stop()
		h.stateSaveTimer = nil
	}
	h.gate.BeginExit()
	h.cancel()
	if h.tray != nil {
		h.tray.Close()
		h.tray = nil
	}
}

func (h *desktop) quit() {
	h.prepareExit()
	mygo.App.Quit()
}

func (h *desktop) saveCloseAction(a controller.CloseAction, done func(error)) {
	r := h.runtime.Load()
	ch := r.business.Settings.SetCloseAction(a)
	if ch == nil {
		done(errors.New("关闭动作设置不可保存"))
		return
	}
	go func() {
		<-ch
		mygo.RunOnMain(func() { done(r.business.Settings.Snapshot().CloseAction.Err) })
	}()
}
