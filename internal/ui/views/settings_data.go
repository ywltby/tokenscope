package views

import (
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/format"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/dialogs"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func (v *SettingsView) usage(c *ui.Context, p theme.Tokens, m locales.Messages, s controller.SettingsSnapshot, b *Business) {
	a := b.Auxiliary
	var cache Result[report.CacheInfo]
	var collecting bool
	var retry cacheAction
	if a != nil {
		cache, collecting, retry = a.cacheSnapshot()
	}
	components.Card(c.Key("history"), p, components.CardOptions{Title: m.UsageData(), Subtitle: m.HistoryNote()}, func() {
		f, e := "—", "—"
		if cache.Known {
			f, e = format.Count(cache.Value.Files), format.Count(cache.Value.Events)
		}
		settingRow(c.Key("files"), p, m.CacheFiles(), true, func() { ui.Text(c, f).FontFeatures("tnum") })
		settingRow(c.Key("requests"), p, m.CacheEvents(), true, func() { ui.Text(c, e).FontFeatures("tnum") })
		if a != nil {
			if collecting || cache.Busy && !cache.Known {
				ui.Text(c, m.Loading()).Role(ui.RoleStatus)
			} else if cache.Err != nil {
				inlineError(c.Key("cache-error"), p, m, cache.Err, func() { a.requestCache(retry) })
			}
			ui.Row(c).Gap(8).Children(func() {
				components.Button(c, p, components.ButtonOptions{Label: m.Refresh(), Disabled: collecting || a.opts.RefreshUsage == nil, OnClick: func() { a.RefreshUsage() }})
				components.Button(c, p, components.ButtonOptions{Label: m.Rebuild(), Disabled: collecting || a.opts.Rebuild == nil, OnClick: func() { a.Rebuild() }})
				components.Button(c, p, components.ButtonOptions{Label: m.Technical(), Kind: components.Text, OnClick: func() {
					v.technical = !v.technical
					if v.technical {
						a.LoadPaths()
					}
				}}).Expanded(v.technical)
			})
			if v.technical {
				info := snapshot(a, &a.paths)
				if cache.Value.Path != "" {
					ui.Text(c, cache.Value.Path).Selectable().FillWidth()
				}
				inlineError(c.Key("paths-error"), p, m, info.Err, func() { a.LoadPaths() })
				if info.Busy {
					ui.Text(c, m.Loading()).Role(ui.RoleStatus)
				}
				if info.Known && len(info.Value) == 0 {
					ui.Text(c, m.NoPaths())
				}
				for _, path := range info.Value {
					ui.Text(c, appName(m, model.AgentKind(path.App))).FontWeight(600)
					ui.Text(c, path.Path).Selectable().FillWidth()
				}
			}
		}
	})
	if a != nil {
		v.ccs(c.Key("ccs"), p, m, a)
	}
}

func (v *SettingsView) ccs(c *ui.Context, p theme.Tokens, m locales.Messages, a *Auxiliary) {
	pre := snapshot(a, &a.preview)
	done := snapshot(a, &a.imported)
	components.Card(c, p, components.CardOptions{Title: m.CcsImport()}, func() {
		ui.Text(c, m.CcsPath()).FontSize(12).TextColor(p.TextSecondary)
		ui.Text(c, fallbackText(a.opts.CCSPath)).Selectable()
		if pre.Known {
			dialogs.CCSImport(c.Key("preview"), p, m, pre.Value, done.Busy, &v.ccsUseSource, &v.ccsOverlap,
				func() { a.Import(v.ccsUseSource, v.ccsOverlap) }, a.DiscardPreview)
			return
		}
		if done.Known && done.Err == nil {
			out := done.Value
			ui.Text(c, m.CcsDone(format.Count(out.RequestsInserted), format.Count(out.RequestsUpdated), format.Count(out.RollupsSnapshotted))).Role(ui.RoleStatus)
			ui.Text(c, m.CcsMergeDone(format.Count(out.RequestsMerged), format.TokenCount(out.RemovedTokens.Total()))).FillWidth().Role(ui.RoleStatus)
			dialogs.CCSCorrections(c, m, m.CcsCorrectionDone, out.RequestsCorrected, out.IncreasedTokens, out.DecreasedTokens)
		}
		inlineError(c.Key("preview-error"), p, m, pre.Err, nil)
		inlineError(c.Key("commit-error"), p, m, done.Err, nil)
		if v.ccsZone == "" {
			v.ccsZone = "local"
		}
		settingRow(c.Key("source-zone"), p, m.CcsZone(), false, func() {
			selectChoice(c, m.CcsZone(), v.ccsZone, zoneChoices(m, v.ccsZone), pre.Busy || done.Busy, func(z string) { v.ccsZone = z })
		})
		ui.Text(c, m.CcsZoneNote()).FontSize(12).TextColor(p.TextSecondary)
		label := m.CcsImport()
		if pre.Busy || done.Busy {
			label = m.Loading()
		}
		components.Button(c, p, components.ButtonOptions{Label: label, Kind: components.Primary,
			Disabled: pre.Busy || done.Busy || a.opts.PreviewCCS == nil, OnClick: func() {
				v.ccsUseSource, v.ccsOverlap = false, false
				a.StartPreview(v.ccsZone)
			},
		}).AlignSelf(ui.End)
	})
}

func (v *SettingsView) prices(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, dark bool, s controller.SettingsSnapshot, b *Business, height float32) {
	a := b.Auxiliary
	res := b.Resources
	var resource controller.PricingSnapshot
	var view Result[report.PricingView]
	if res != nil {
		resource = res.PricingSnapshot()
	}
	if a != nil {
		view = snapshot(a, &a.price)
		if view.Known && !view.Busy && resource.SyncRevision != v.priceSync && a.LoadPrices() {
			v.priceSync = resource.SyncRevision
		}
	}
	components.Card(c, p, components.CardOptions{}, func() {
		settingRow(c.Key("auto-sync"), p, m.AutoPricing(), true, func() {
			switchControl(c, p, m.AutoPricing(), s.PriceAutoSync.Value, !s.PriceAutoSync.Known || s.PriceAutoSync.Saving, func(on bool) { b.Settings.SetPriceAutoSync(on) })
		})
		writeFeedback(c.Key("auto-sync-write"), p, m, s.PriceAutoSync.Saving, s.PriceAutoSync.Err)
		ui.Row(c).FillWidth().Gap(12).Children(func() {
			var availability [3]bool
			var counts [3]int
			if x := resource.Status; x != nil {
				availability = [3]bool{x.ExternalValidCount > 0, x.ModelsDevAvailable, x.OpenRouterAvailable}
				counts = [3]int{x.ExternalValidCount, x.ModelsDevValidCount, x.OpenRouterValidCount}
			}
			for i, label := range []string{m.External(), "models.dev", "OpenRouter"} {
				state, col := m.Unknown(), p.TextSecondary
				if resource.Status != nil {
					state = m.Unavailable()
					if availability[i] {
						state, col = m.Available(), p.Success
					}
					state += " · " + format.GroupDecimalInteger(strconv.Itoa(counts[i]))
				}
				ui.Column(c).Grow(1).Gap(4).Children(func() {
					ui.Text(c, label).FontWeight(600)
					ui.Text(c, state).TextColor(col).FontSize(12)
				})
			}
		})
		ui.Row(c).Gap(8).Children(func() {
			if res != nil {
				components.Button(c, p, components.ButtonOptions{Label: m.SyncPricing(), Disabled: resource.Syncing, OnClick: func() { res.SyncPricing() }})
			}
			if a != nil {
				components.Button(c, p, components.ButtonOptions{Label: m.OpenPricing(), Disabled: a.opts.OpenPath == nil, OnClick: a.OpenPricing})
				components.Button(c, p, components.ButtonOptions{Label: m.Refresh(), Disabled: view.Busy, OnClick: func() { a.LoadPrices() }})
			}
		})
		components.NoticeBar(c.Key("price-warnings"), p, noticeOpts(m, priceNotice(m, resource, res), true))
		if a != nil {
			inlineError(c.Key("price-file-error"), p, m, snapshot(a, &a.open).Err, nil)
			inlineError(c.Key("price-table-error"), p, m, view.Err, func() { a.LoadPrices() })
		}
		if view.Known || view.Busy {
			ui.Text(c, m.PriceTable()).FontSize(17).Role(ui.RoleHeading).Level(2).FontWeight(600)
			ui.Text(c, m.UnitPrice()).FontSize(12).TextColor(p.TextSecondary)
			if !view.Known {
				ui.Text(c, m.Loading()).Role(ui.RoleStatus)
				return
			}
			v.priceRows(c.Key("price-table"), m, lang, dark, view, max(96, height-310))
		}
	})
}

func (v *SettingsView) priceRows(c *ui.Context, m locales.Messages, lang string, dark bool, result Result[report.PricingView], height float32) {
	entries := result.Value.Entries
	labels := bucketLabels(m)
	columns := []string{m.Model(), m.PriceSource()}
	for _, label := range labels {
		columns = append(columns, label+" ($/M)")
	}
	cell := func(r, col int) string {
		e := entries[r]
		switch col {
		case 0:
			if e.Name != nil {
				return *e.Name + " · " + e.Prefix
			}
			return e.Prefix
		case 1:
			return e.Source
		default:
			rate := [4]pricing.RateSpec{e.Input, e.Output, e.CacheWrite, e.CacheRead}[col-2]
			return priceRateText(m, lang, rate)
		}
	}
	p := theme.Palette(dark)
	components.ScrollTable(c, &v.priceTable, components.ScrollTableOptions{
		Key: "prices", Revision: strconv.FormatUint(result.Revision, 10), Label: m.PriceTable(), Columns: columns, Rows: len(entries), Dark: dark, MaxHeight: height,
		RowKey: func(i int) string {
			e := entries[i]
			return strings.Join([]string{e.Source, e.Prefix, valueOrEmpty(e.Channel)}, "\x1f")
		},
		CellText: cell,
		Cell: func(r, col int) {
			text := ui.Text(c, cell(r, col))
			if col >= 2 {
				components.SelectableNumberClicked(text)
			} else {
				text.Selectable()
			}
			if col == 0 && entries[r].HasTieredPricing {
				priceRuleDetails(c.Key("rules"), p, m, lang, entries[r])
			}
		},
	})
}

func priceRateText(m locales.Messages, lang string, rate pricing.RateSpec) string {
	if rate.IsUnknown() {
		return m.Unknown()
	}
	if rate.Kind == pricing.RateSameAsInput {
		return m.SameAsInput()
	}
	return format.Money(rate.Value.String(), format.Unit, displayLocale(lang))
}

func priceRuleDetails(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, e pricing.PricingEntry) {
	tags := make([]string, 0, 2)
	if len(e.Segments) > 0 {
		tags = append(tags, m.PriceSegment())
	}
	if len(e.Schedules) > 0 {
		tags = append(tags, m.PriceSchedule())
	}
	if len(tags) == 0 {
		return
	}
	rates := func(r pricing.PriceRates) {
		names := bucketLabels(m)
		for i, rate := range [4]pricing.RateSpec{r.Input, r.Output, r.CacheWrite, r.CacheRead} {
			if !rate.IsUnknown() {
				ui.Text(c, names[i]+" · "+priceRateText(m, lang, rate))
			}
		}
		if t := r.CacheWriteTiers; t != nil {
			if !t.FiveMin.IsUnknown() {
				ui.Text(c, m.CacheWrite()+" (5m) · "+priceRateText(m, lang, t.FiveMin))
			}
			if !t.OneHour.IsUnknown() {
				ui.Text(c, m.CacheWrite()+" (1h) · "+priceRateText(m, lang, t.OneHour))
			}
		}
	}
	segments := func(list []pricing.PriceSegment) {
		for _, tier := range list {
			if tier.Label != nil {
				ui.Text(c, *tier.Label).FontWeight(600)
			}
			minimum := format.Count(tier.MinTokens)
			rng := m.PriceTokenMin(minimum)
			if tier.MaxTokens != nil {
				rng = m.PriceTokenRange(minimum, format.Count(*tier.MaxTokens))
			}
			ui.Text(c, rng)
			rates(tier.Prices)
		}
	}
	helpPopover(c, p, strings.Join(tags, " · "), m.PriceRuleDetails(e.Prefix), 11, true, func() {
		ui.Text(c, m.PriceRuleDetails(e.Prefix)).FontWeight(700)
		ui.Text(c, m.UnitPrice()).TextColor(p.TextSecondary)
		segments(e.Segments)
		for _, schedule := range e.Schedules {
			if schedule.Label != nil {
				ui.Text(c, *schedule.Label).FontWeight(600)
			}
			zone := "UTC"
			if schedule.Timezone != nil {
				zone = *schedule.Timezone
			}
			ui.Text(c, zone)
			rates(schedule.Prices)
			for _, period := range schedule.Periods {
				if period.Label != nil {
					ui.Text(c, *period.Label).FontWeight(600)
				}
				hours := period.StartTime + "–" + period.EndTime
				if len(period.Weekdays) != 0 {
					hours += " · " + strings.Join(period.Weekdays, ", ")
				}
				ui.Text(c, hours)
				rates(period.Prices)
			}
			segments(schedule.Segments)
		}
	})
}

func valueOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
