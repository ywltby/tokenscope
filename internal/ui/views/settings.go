package views

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/dialogs"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

const (
	sectionGeneral = iota
	sectionSources
	sectionUsage
	sectionPricing
	sectionProxy
	sectionAppearance
	sectionAbout
	sectionCount
)

type SettingsView struct {
	proxy                    proxyDraft
	section                  int
	scroll                   [sectionCount]pageScroll
	resetOpen                bool
	legacyIDEOpen            bool
	resetApp                 model.AgentKind
	legalOpen                bool
	legal                    dialogs.LegalDocument
	technical                bool
	ccsZone                  string
	ccsUseSource, ccsOverlap bool
	priceLoaded              bool
	priceSync                uint64
	priceTable               components.ScrollTableState
}

func (v *SettingsView) choose(b *Business, idx int) {
	v.section = idx
	if idx == sectionPricing && !v.priceLoaded && b.Auxiliary != nil {
		if b.Resources != nil {
			v.priceSync = b.Resources.PricingSnapshot().SyncRevision
		}
		v.priceLoaded = b.Auxiliary.LoadPrices()
	}
}

func (v *SettingsView) render(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, dark bool,
	s controller.SettingsSnapshot, b *Business, version func() string) {
	w, h := c.Size()
	narrow := w <= 1100
	margin, top := float32(32), float32(68)
	if narrow {
		margin, top = 20, 112
	}
	contentW := min(1200, w-2*margin)
	sections := [sectionCount]string{m.General(), m.DataSources(), m.UsageData(), m.Pricing(), m.Proxy(), m.Appearance(), m.About()}
	showSection := func() {
		idx := v.section
		v.scroll[idx].element(c.Key(sectionsKey(idx))).Label(sections[idx]).Children(func() {
			ui.Column(c).FillWidth().Padding(top, 0, 20).Gap(16).Children(func() {
				ui.Text(c, sections[idx]).FontSize(13).FontWeight(600).Role(ui.RoleHeading).Level(1).TextColor(p.TextSecondary)
				if s.ReadError != nil && b.Settings != nil {
					inlineError(c.Key("settings-error"), p, m, s.ReadError, func() { b.Settings.Refresh() })
				}
				switch idx {
				case sectionGeneral:
					v.general(c.Key("general"), p, m, s, b)
				case sectionSources:
					v.sources(c.Key("sources"), p, m, s, b)
				case sectionUsage:
					v.usage(c.Key("usage"), p, m, s, b)
				case sectionPricing:
					v.prices(c.Key("prices"), p, m, lang, dark, s, b, h-top)
				case sectionProxy:
					v.proxy.render(c.Key("proxy"), p, m, s.Proxy, b)
				case sectionAppearance:
					v.appearance(c.Key("appearance"), p, m, s, b)
				case sectionAbout:
					v.about(c.Key("about"), p, m, version, b.StartupDiagnostics)
				}
			})
		})
	}
	ui.Box(c).Fill().Children(func() {
		if narrow {
			ui.Column(c).Width(contentW).FillHeight().AlignSelf(ui.Center).Children(showSection)
			ui.Row(c.Key("settings-tabs")).Absolute().Top(52).Left(0).Right(0).Height(46).ZIndex(1).
				AlignItems(ui.Center).Justify(ui.Center).Material(theme.GlassSurface(p.Glass, 20)).Children(func() {
				items := make([]components.Segment, len(sections))
				for i, s := range sections {
					items[i] = components.Segment{Label: s}
				}
				components.Segmented(c, p, components.SegmentedOptions{Label: m.NavSettings(), Selected: &v.section, Items: items, OnChange: func(i int) { v.choose(b, i) }})
			})
		} else {
			ui.Row(c).Width(contentW).FillHeight().AlignSelf(ui.Center).AlignItems(ui.Start).Gap(20).Children(func() {
				ui.Column(c).Width(168).Shrink(0).Padding(top, 0, 0).Children(func() {
					ui.Column(c).FillWidth().Padding(8).Gap(4).Role(ui.RoleNavigation).Label(m.NavSettings()).
						Material(theme.GlassSurface(p.Surface, 20)).Radius(14).Border(1, p.GlassStroke).Children(func() {
						for i, label := range sections {
							components.Button(c.Key(i), p, components.ButtonOptions{Label: label, Kind: components.Text,
								Selected: i == v.section, OnClick: func() { v.choose(b, i) },
							}).FillWidth().Justify(ui.Start).AccessSelected(i == v.section)
						}
					})
				})
				ui.Column(c).Grow(1).FillHeight().Children(showSection)
			})
		}
	})
	dialogs.SourceResetConfirm(c.Key("source-reset"), p, m, appName(m, v.resetApp), &v.resetOpen, func() {
		if b.Settings == nil {
			return
		}
		if done := b.Settings.ResetSourceToDefault(v.resetApp); done != nil {
			afterSourceChange(b, done, v.resetApp, false)
		}
	})
	dialogs.LegacyIDEConfirm(c.Key("enable-legacy-ide"), p, m, &v.legacyIDEOpen, func() {
		source := s.Sources[model.AntigravityIDE]
		if b.Settings != nil && source.Enabled.Known && !source.Enabled.Value && !source.Enabled.Saving && !source.Resetting {
			setSourceSwitch(b, model.AntigravityIDE, true)
		}
	})
	dialogs.ShowLegal(c.Key("legal"), p, m, lang, v.legal, &v.legalOpen)
}

func sectionsKey(idx int) string { return fmt.Sprintf("section-%d", idx) }

func settingRow(c *ui.Context, p theme.Tokens, label string, line bool, control func()) {
	ui.Column(c).FillWidth().Children(func() {
		ui.Row(c).FillWidth().MinHeight(42).AlignItems(ui.Center).Gap(12).Children(func() {
			ui.Text(c, label).Grow(1)
			control()
		})
		if line {
			ui.Box(c).FillWidth().Height(1).Background(p.Separator)
		}
	})
}

func inlineError(c *ui.Context, p theme.Tokens, m locales.Messages, err error, retry func()) {
	if err == nil {
		return
	}
	n := components.Notice{Text: err.Error(), Severity: components.NoticeError}
	if retry != nil {
		n.Actions = []components.NoticeAction{{Label: m.Retry(), Run: retry}}
	}
	components.NoticeBar(c, p, noticeOpts(m, []components.Notice{n}, true))
}

func writeFeedback(c *ui.Context, p theme.Tokens, m locales.Messages, busy bool, err error) {
	if busy {
		ui.Text(c, m.Saving()).Role(ui.RoleStatus).FontSize(12).TextColor(p.TextSecondary)
	}
	if err != nil {
		inlineError(c, p, m, err, nil)
	}
}

type choice struct{ key, label string }

func selectChoice(c *ui.Context, label, key string, opts []choice, disabled bool, set func(string)) {
	labels := make([]string, len(opts))
	shown := key
	for i, opt := range opts {
		labels[i] = opt.label
		if opt.key == key {
			shown = opt.label
		}
	}
	control := ui.Select(c, &shown, labels).Label(label).MinWidth(160).MaxWidth(240).Height(32).Disabled(disabled)
	if control.Changed() {
		for _, opt := range opts {
			if opt.label == shown {
				set(opt.key)
				break
			}
		}
	}
}

func switchControl(c *ui.Context, p theme.Tokens, label string, value, disabled bool, set func(bool)) {
	on := value
	sw := ui.SwitchBase(c, &on).Label(label).Size(38, 24).Radius(12).Disabled(disabled).FocusRingColor(p.Accent)
	fill, knob := p.ControlStroke, p.OnAccent
	if c.Theme().Dark {
		fill = p.ControlStrokeHover
	}
	if on {
		fill = p.AccentFill
	}
	sw.Background(fill).Draw(func(q *ui.Painter, r ui.Rect) {
		x := r.X + 3
		if on {
			x = r.X + r.W - 21
		}
		q.Fill(ui.Rect{X: x, Y: r.Y + 3, W: 18, H: 18}, knob, 9)
	})
	if sw.Changed() {
		set(on)
	}
}

func zoneChoices(m locales.Messages, zone string) []choice {
	base := []choice{{"local", m.LocalZone()}, {"Asia/Shanghai", "Asia/Shanghai"}, {"UTC", "UTC"},
		{"Asia/Tokyo", "Asia/Tokyo"}, {"Asia/Singapore", "Asia/Singapore"}, {"Asia/Hong_Kong", "Asia/Hong_Kong"},
		{"Europe/London", "Europe/London"}, {"Europe/Paris", "Europe/Paris"}, {"America/New_York", "America/New_York"},
		{"America/Chicago", "America/Chicago"}, {"America/Los_Angeles", "America/Los_Angeles"}, {"Australia/Sydney", "Australia/Sydney"}}
	for _, o := range base {
		if o.key == zone || zone == "" {
			return base
		}
	}
	return append(base, choice{zone, zone})
}

func (v *SettingsView) general(c *ui.Context, p theme.Tokens, m locales.Messages, s controller.SettingsSnapshot, b *Business) {
	components.Card(c, p, components.CardOptions{}, func() {
		settingRow(c.Key("timezone"), p, m.Timezone(), true, func() {
			selectChoice(c, m.Timezone(), s.Timezone.Value, zoneChoices(m, s.Timezone.Value), !s.Timezone.Known,
				func(z string) { b.Settings.SetTimezone(z) })
		})
		writeFeedback(c.Key("tz-write"), p, m, s.Timezone.Saving, s.Timezone.Err)
		settingRow(c.Key("close-action"), p, m.CloseTitle(), true, func() {
			selectChoice(c, m.CloseTitle(), string(s.CloseAction.Value), []choice{{"ask", m.Asking()}, {"minimize", m.Minimize()}, {"quit", m.Exit()}},
				!s.CloseAction.Known, func(k string) { b.Settings.SetCloseAction(controller.CloseAction(k)) })
		})
		writeFeedback(c.Key("close-write"), p, m, s.CloseAction.Saving, s.CloseAction.Err)
		a := b.Auxiliary
		var auto Result[bool]
		if a != nil {
			auto = snapshot(a, &a.autostart)
		}
		settingRow(c.Key("autostart"), p, m.Autostart(), true, func() {
			switchControl(c, p, m.Autostart(), auto.Value, !auto.Known || auto.Busy, func(on bool) { a.Autostart(on) })
		})
		if a != nil && auto.Err != nil {
			inlineError(c.Key("autostart-error"), p, m, auto.Err, func() { a.LoadAutostart() })
		}
		settingRow(c.Key("language"), p, m.Language(), false, func() {
			lang := s.Language.Value
			if lang == "" {
				lang = displayLocale(c.Locale())
			}
			selectChoice(c, m.Language(), lang, []choice{{"zh-Hans", "简体中文"}, {"en", "English"}}, !s.Language.Known, func(k string) { b.Settings.SetLanguage(k) })
		})
		writeFeedback(c.Key("lang-write"), p, m, s.Language.Saving, s.Language.Err)
	})
}

func (v *SettingsView) sources(c *ui.Context, p theme.Tokens, m locales.Messages, s controller.SettingsSnapshot, b *Business) {
	components.Card(c, p, components.CardOptions{}, func() {
		ui.Column(c).Gap(2).FillWidth().Children(func() {
			settingRow(c.Key("interval"), p, m.AutoInterval(), true, func() {
				choices := []choice{{"5", "5s"}, {"10", "10s"}, {"30", "30s"}, {"60", "1m"}, {"300", "5m"}, {"600", "10m"}}
				selectChoice(c, m.AutoInterval(), strconv.FormatUint(uint64(s.CollectInterval.Value), 10), choices, b.Settings == nil, func(k string) {
					for i, o := range choices {
						if o.key == k {
							b.Settings.SetCollectInterval([6]uint32{5, 10, 30, 60, 300, 600}[i])
							break
						}
					}
				})
			})
			writeFeedback(c.Key("interval-write"), p, m, s.CollectInterval.Saving, s.CollectInterval.Err)
			for i, id := range agentIDs[1:] {
				ctx := c.Key(id)
				key := string(id) + "-"
				item := s.Sources[id]
				name := appName(m, id)
				settingRow(ctx, p, name, i < len(agentIDs)-2, func() {
					switchControl(ctx, p, name, item.Enabled.Value, !item.Enabled.Known || item.Enabled.Saving || item.Resetting, func(on bool) {
						if id == model.AntigravityIDE && on {
							v.legacyIDEOpen = true
							return
						}
						setSourceSwitch(b, id, on)
					})
				})
				writeFeedback(ctx.Key(key+"write"), p, m, item.Enabled.Saving || item.Resetting, item.Enabled.Err)
				inlineError(ctx.Key(key+"reset-error"), p, m, item.ResetError, nil)
				if item.HasLegacyCustom {
					components.Button(ctx.Key(key+"reset"), p, components.ButtonOptions{Label: m.ResetSource(), Description: m.ResetSourceTitle(name), Kind: components.Text,
						Disabled: item.Resetting || item.Enabled.Saving, OnClick: func() { v.resetApp = id; v.resetOpen = true },
					}).AlignSelf(ui.End)
				}
			}
		})
		if b.Resources != nil {
			source := b.Resources.SourceSnapshot()
			items := sourceNotices(m, source.Rows)
			if source.ReadError != nil {
				items = append(items, components.Notice{Text: m.SourceReadError() + " · " + source.ReadError.Error(), Severity: components.NoticeError,
					Actions: []components.NoticeAction{{Label: m.Retry(), Run: func() { b.Resources.ReadSourceStatus() }}}})
			}
			components.NoticeBar(c.Key("source-notices"), p, noticeOpts(m, items, true))
		}
	})
}

func setSourceSwitch(b *Business, id model.AgentKind, on bool) {
	if done := b.Settings.SetSourceEnabled(id, on); done != nil {
		afterSourceChange(b, done, id, on)
	}
}

func afterSourceChange(b *Business, done <-chan struct{}, agent model.AgentKind, enabled bool) {
	go func() {
		<-done
		if agent == model.AntigravityIDE && enabled {
			state := b.Settings.Snapshot().Sources[agent].Enabled
			if state.Err != nil || !state.Known || !state.Value || state.Saving {
				return
			}
			if b.CollectLegacyIDE != nil {
				b.CollectLegacyIDE()
			}
		}
		if b.Resources != nil {
			b.Resources.ReadSourceStatus()
		}
		if b.Auxiliary != nil {
			b.Auxiliary.LoadPaths()
		}
		if b.Dashboard != nil {
			b.Dashboard.Refresh(controller.RefreshAuto)
		}
	}()
}

func (v *SettingsView) appearance(c *ui.Context, p theme.Tokens, m locales.Messages, s controller.SettingsSnapshot, b *Business) {
	components.Card(c, p, components.CardOptions{}, func() {
		settingRow(c.Key("theme"), p, m.Theme(), true, func() {
			if b.Settings != nil && s.Theme.Known {
				themePicker(c, p, m, s.Theme.Value, false, func(name string) { b.Settings.SetTheme(name) })
			}
		})
		writeFeedback(c.Key("theme-write"), p, m, s.Theme.Saving, s.Theme.Err)
		ui.Text(c, m.TokenColors()).FontWeight(600).Role(ui.RoleHeading).Level(2)
		labels, colors := bucketLabels(m), chartColors(p, s.TokenColors.Value)
		for i, label := range labels {
			ctx := c.Key(i)
			settingRow(ctx, p, label, i < len(labels)-1, func() {
				value := colors[i]
				if ui.ColorWell(ctx, &value).Label(label).Disabled(!s.TokenColors.Known).Changed() {
					next := s.TokenColors.Value
					next[i] = fmt.Sprintf("#%02X%02X%02X", value.R, value.G, value.B)
					b.Settings.SetTokenColors(next)
				}
			})
		}
		writeFeedback(c.Key("colors-write"), p, m, s.TokenColors.Saving, s.TokenColors.Err)
		components.Button(c, p, components.ButtonOptions{Label: m.ResetColors(), Disabled: !s.TokenColors.Known, OnClick: func() {
			b.Settings.SetTokenColors([4]string{})
		}}).AlignSelf(ui.End)
	})
}

func fallbackText(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}
