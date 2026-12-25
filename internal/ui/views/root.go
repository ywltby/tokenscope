// Package views composes retained native pages behind the paired privacy gate.
package views

import (
	"context"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/dialogs"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

// Business is allocated by the privacy initializer. A quarantined root
// never reads these dependencies, even when its window receives a close.
type Business struct {
	Dashboard          *controller.Controller
	Settings           *controller.SettingsController
	Resources          *controller.Resources
	Auxiliary          *Auxiliary
	Initial            controller.QuerySpec
	DrillLabel         string
	Collection         func() collectionstatus.Status
	OnQueryChange      func(report.SummaryOptions)
	OnManualRefresh    func()
	CollectLegacyIDE   func()
	StartupDiagnostics func() []string
}

type RootOptions struct {
	Context context.Context
	Gate    *privacy.Gate[Business]
	Version func() string
	OnQuit  func()
	// OnTheme applies the source and returns its effective appearance for
	// this frame, including when the system replaces an explicit source.
	OnTheme    func(string) bool
	OnLanguage func(string)
	// OnCloseChoice is called only for an explicit business close dialog.
	OnCloseChoice func(controller.CloseAction, bool)
	CloseError    func() error
}

type RootView struct {
	opt                        RootOptions
	page                       int
	settingsVisited            bool
	legalTab                   int
	privacyExitOpen, closeOpen bool
	checkingSince              time.Time

	business                *Business
	dashboard               DashboardView
	settings                SettingsView
	lastTheme, lastLanguage string
	seenPriceSync           uint64
}

// NewRoot does not start any operation. StartBootstrap can be called once
// the initial window with the system canvas has been constructed.
func NewRoot(o RootOptions) *RootView {
	if o.Context == nil {
		o.Context = context.Background()
	}
	return &RootView{opt: o, lastTheme: "", lastLanguage: ""}
}

func (v *RootView) StartBootstrap() {
	go v.opt.Gate.Bootstrap(v.opt.Context)
}

// ShowClosePrompt is called on the UI thread by the native shell. An
// unready gate always uses the quarantined exit confirmation.
func (v *RootView) ShowClosePrompt() {
	if _, err := v.opt.Gate.RequireBusiness(); err != nil {
		v.privacyExitOpen = true
		return
	}
	v.closeOpen = true
}

func (v *RootView) ClosePromptOpen() bool { return v.privacyExitOpen || v.closeOpen }

func (v *RootView) Render(c *ui.Context) {
	b, err := v.opt.Gate.RequireBusiness()
	dark, lang := c.Theme().Dark, c.Locale()
	var prefs controller.SettingsSnapshot
	if err == nil && !v.privacyExitOpen {
		if b.Settings != nil {
			prefs = b.Settings.Snapshot()
		}
		switch prefs.Theme.Value {
		case "light":
			dark = false
		case "dark":
			dark = true
		}
		if prefs.Language.Value != "" {
			lang = prefs.Language.Value
		}
		if prefs.Theme.Known && prefs.Theme.Value != v.lastTheme {
			v.lastTheme = prefs.Theme.Value
			if v.opt.OnTheme != nil {
				dark = v.opt.OnTheme(v.lastTheme)
			}
		}
		if prefs.Language.Known && prefs.Language.Value != v.lastLanguage {
			v.lastLanguage = prefs.Language.Value
			if v.opt.OnLanguage != nil {
				v.opt.OnLanguage(v.lastLanguage)
			}
		}
	}
	theme.Apply(c, dark)
	p := theme.Palette(dark)
	m := locales.In(lang)
	theme.Ambient(c, p, func() {
		if err != nil || v.privacyExitOpen {
			v.renderBoot(c, p, m, lang)
			return
		}
		if v.business != b {
			v.business = b
			v.dashboard = DashboardView{spec: b.Initial, drillLabel: b.DrillLabel}
			v.settings = SettingsView{}
		}
		v.renderBusiness(c, p, m, lang, dark, prefs, b)
	})
}

func (v *RootView) renderBoot(c *ui.Context, p theme.Tokens, m locales.Messages, lang string) {
	s := v.opt.Gate.Snapshot()
	ui.Column(c).Fill().AlignItems(ui.Center).Justify(ui.Center).Gap(8).Children(func() {
		if s.Phase == privacy.Exiting {
			ui.Text(c, m.BootExiting()).Role(ui.RoleStatus)
			return
		}
		if s.Phase == privacy.Checking {
			ui.Text(c, m.BootChecking()).Role(ui.RoleStatus)
			if v.checkingSince.IsZero() {
				v.checkingSince = c.Now()
			}
			since := v.checkingSince
			if !s.CheckingSince.IsZero() {
				since = s.CheckingSince
			}
			remaining := privacy.BootstrapSlowTime - c.Now().Sub(since)
			if remaining <= 0 {
				ui.Text(c, m.BootSlow()).Role(ui.RoleStatus)
				v.bootRetryButton(c, p, m)
			} else {
				c.After(remaining)
			}
			return
		}
		v.checkingSince = time.Time{}
		if s.Err != nil {
			ui.Text(c, m.BootError()).Role(ui.RoleAlert)
			ui.Text(c, s.Err.Error()).MaxWidth(620).FontSize(12)
			v.bootRetryButton(c, p, m)
		}
		if s.Phase == privacy.Starting || s.Phase == privacy.SavingConsent || s.Phase == privacy.Ready {
			ui.Text(c, m.BootStarting()).Role(ui.RoleStatus)
		}
		// Initialization can still be pending or fail after consent was verified.
		if s.Consent == settings.ConsentGranted {
			return
		}
		dialogs.PrivacyConsent(c.Key("consent"), p, m, lang, &v.legalTab, s.Phase == privacy.SavingConsent,
			func() { go v.opt.Gate.Accept(v.opt.Context) }, func() { v.privacyExitOpen = true })
	})
	dialogs.PrivacyExit(c.Key("privacy-exit"), p, m, &v.privacyExitOpen, func() {
		v.opt.Gate.BeginExit()
		if v.opt.OnQuit != nil {
			v.opt.OnQuit()
		}
	})
}

func (v *RootView) bootRetryButton(c *ui.Context, p theme.Tokens, m locales.Messages) {
	components.Button(c, p, components.ButtonOptions{Label: m.BootRetry(), OnClick: func() { go v.opt.Gate.RetryBootstrap(v.opt.Context) }})
}

func (v *RootView) renderBusiness(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, dark bool, prefs controller.SettingsSnapshot, b *Business) {
	if b.Resources != nil {
		revision := b.Resources.PricingSnapshot().SyncRevision
		if revision != v.seenPriceSync {
			v.seenPriceSync = revision
			if b.Dashboard != nil {
				b.Dashboard.Refresh(controller.RefreshAuto)
			}
		}
	}
	v.dashboard.syncSources(b, prefs)
	if v.page == 0 {
		v.dashboard.syncPreferences(b, prefs)
	}
	ui.Column(c).Fill().Children(func() {
		// The bar sits above the content and composites over the same
		// scroll layer, not a second independently scrolling navigation.
		ui.Box(c).Fill().Children(func() {
			if v.page == 0 {
				v.dashboard.render(c.Key("dashboard"), p, m, lang, dark, prefs, b, func() { v.changePage(1); v.settings.choose(b, sectionSources) })
			} else {
				v.settings.render(c.Key("settings-page"), p, m, lang, dark, prefs, b, v.opt.Version)
			}
			ui.Row(c.Key("navigation")).Absolute().Top(0).Left(0).Right(0).Height(52).ZIndex(10).
				AlignItems(ui.Center).Padding(0, 20).Gap(16).
				Material(theme.GlassSurface(p.Glass, 20)).Children(func() {
				ui.Text(c, "TokenScope").FontSize(17).FontWeight(600).SingleLine().Shrink(0)
				components.Segmented(c.Key("pages"), p, components.SegmentedOptions{
					Label: m.NavPages(), Selected: &v.page, Items: []components.Segment{{Label: m.Summary()}, {Label: m.Settings()}},
					OnChange: v.changePage,
				})
				ui.Box(c).Grow(1)
				if b.Settings != nil && prefs.Theme.Known {
					themePicker(c.Key("nav-theme"), p, m, prefs.Theme.Value, true, func(name string) { b.Settings.SetTheme(name) })
				}
				ui.Box(c).Absolute().Bottom(0).Left(0).Right(0).Height(1).Background(p.Separator)
			})
		})
	})
	dialogs.CloseConfirmWithError(c.Key("close"), p, m, &v.closeOpen, v.opt.CloseError, func(a controller.CloseAction, remember bool) {
		if v.opt.OnCloseChoice != nil {
			v.opt.OnCloseChoice(a, remember)
		}
	})
}

func (v *RootView) changePage(page int) {
	// The segmented control stores its new selection before this callback.
	if page == 1 && v.business != nil {
		if v.settingsVisited && v.business.Settings != nil {
			v.business.Settings.Refresh()
		}
		v.settingsVisited = true
	}
	v.page = page
	if v.business != nil && v.business.Dashboard != nil {
		v.business.Dashboard.SetSummaryVisible(page == 0)
	}
}

func themePicker(c *ui.Context, p theme.Tokens, m locales.Messages, name string, icons bool, set func(string)) {
	values := [3]string{"light", "dark", "system"}
	idx := 2
	for i, key := range values {
		if name == key {
			idx = i
		}
	}
	labels := [3]string{m.ThemeLight(), m.ThemeDark(), m.ThemeSystem()}
	options := make([]components.Segment, len(labels))
	for i, label := range labels {
		options[i].Label = label
		if icons {
			symbol := themeSymbols[i]
			options[i].Icon = func(ctx *ui.Context, ink ui.Color) {
				ui.Icon(ctx, symbol).Size(16, 16).TextColor(ink).AccessHidden(true)
			}
		}
	}
	components.Segmented(c, p, components.SegmentedOptions{Label: m.Theme(), Selected: &idx, Items: options, OnChange: func(i int) { set(values[i]) }})
}

func lineIcon(s string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round">` + s + `</svg>`))
}

var themeSymbols = [3]*ui.SVG{
	lineIcon(`<path d="M12 4v2m0 12v2M4 12h2m12 0h2M6.4 6.4l1.4 1.4m8.4 8.4 1.4 1.4M6.4 17.6l1.4-1.4m8.4-8.4 1.4-1.4"/><circle cx="12" cy="12" r="4"/>`),
	lineIcon(`<path d="M20 15.5A8.5 8.5 0 0 1 8.5 4 8.5 8.5 0 1 0 20 15.5Z"/>`),
	lineIcon(`<rect x="4" y="5" width="16" height="12" rx="2"/><path d="M9 20h6m-3-3v3"/>`),
}

func displayLocale(lang string) string {
	if strings.HasPrefix(lang, "en") {
		return "en"
	}
	return "zh-Hans"
}

type pageScroll struct {
	state ui.ScrollState
	lastY float32
	last  time.Time
}

func (s *pageScroll) element(c *ui.Context) ui.Element {
	if s.lastY != s.state.Y {
		s.lastY = s.state.Y
		s.last = c.Now()
	}
	show := !s.last.IsZero() && c.Now().Sub(s.last) < 800*time.Millisecond
	if show {
		c.After(800*time.Millisecond - c.Now().Sub(s.last))
	}
	return ui.Scroll(c).Fill().TrackScroll(&s.state).KeepScrollbars(true).Scrollbars(show).Focusable()
}
