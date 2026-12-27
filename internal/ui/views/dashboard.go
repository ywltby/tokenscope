package views

import (
	"fmt"
	"math/big"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/format"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/ui/charts"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
	"github.com/ywltby/tokenscope/resources/icons"
)

var agentIDs = model.AgentKinds()
var agentIcons = map[model.AgentKind]ui.ImageSource{
	"":               lineIcon(`<rect x="4" y="4" width="6" height="6" rx="1"/><rect x="14" y="4" width="6" height="6" rx="1"/><rect x="4" y="14" width="6" height="6" rx="1"/><rect x="14" y="14" width="6" height="6" rx="1"/>`),
	model.ClaudeCode: icons.Claude, model.Codex: icons.OpenAI, model.WorkBuddy: icons.WorkBuddy, model.WorkBuddyAI: icons.WorkBuddy,
	model.AntigravityCLI: icons.Antigravity, model.AntigravityIDE: icons.AntigravityIDE, model.CodeBuddyCLI: icons.CodeBuddy,
	model.ZCode: icons.ZCode, model.DeepSeekHarness: icons.DeepSeekHarness, model.MiMo: icons.MiMo,
	model.Qoder: icons.Qoder, model.QoderCN: icons.QoderCN, model.OpenCode: icons.OpenCode,
}
var dimensions = [4]aggregate.GroupBy{aggregate.ByDay, aggregate.ByModel, aggregate.ByProject, aggregate.ByAgent}

func appName(id model.AgentKind) string {
	switch id {
	case model.ClaudeCode:
		return "Claude Code"
	case model.Codex:
		return "Codex"
	case model.WorkBuddy:
		return "WorkBuddy"
	case model.WorkBuddyAI:
		return "WorkBuddy AI"
	case model.AntigravityCLI:
		return "Antigravity CLI"
	case model.AntigravityIDE:
		return model.AntigravityIDEName
	case model.CodeBuddyCLI:
		return "CodeBuddy CLI"
	case model.DeepSeekHarness:
		return "DeepSeek Harness"
	case model.MiMo:
		return "Xiaomi MiMo"
	case model.ZCode:
		return "ZCode"
	case model.Qoder:
		return "Qoder"
	case model.QoderCN:
		return "Qoder CN"
	case model.OpenCode:
		return "OpenCode"
	default:
		return string(id)
	}
}

type DashboardView struct {
	scroll                    pageScroll
	trend                     charts.State
	groupTable, eventTable    components.ScrollTableState
	groupSort                 aggregationSort
	date                      components.DatePickerState
	spec                      controller.QuerySpec
	drillLabel                string
	selection, groupSelection uint64
	readUntil                 time.Time
	lastRead                  collectionstatus.Status
	lastTimezone              string
}

// Observe only committed changes. A switch is optimistic while saving,
// and the first settings read can finish after the first dashboard frame.
func (v *DashboardView) syncSources(b *Business, pref controller.SettingsSnapshot) {
	next := v.spec.Options.DisabledApps
	for id, source := range pref.Sources {
		if enabled := source.Enabled; enabled.Known && !enabled.Saving {
			next.Set(id, !enabled.Value)
		}
	}
	if next == v.spec.Options.DisabledApps {
		return
	}
	v.spec.Options.DisabledApps = next
	save := v.spec.Options.Agent != nil || v.spec.Events.Project != nil || v.spec.Events.Model != nil || v.spec.Events.Day != nil
	if app := v.spec.Options.Agent; app != nil {
		if !next.Contains(*app) {
			// An unrelated switch does not change a single app's pages.
			return
		}
		v.spec.Options.Agent = nil
	}
	v.clearDrill()
	v.updateQuery(b, save)
}

func (v *DashboardView) syncPreferences(b *Business, pref controller.SettingsSnapshot) {
	if pref.Timezone.Known && v.lastTimezone != pref.Timezone.Value {
		v.lastTimezone = pref.Timezone.Value
		if v.spec.Options.Timezone == nil || *v.spec.Options.Timezone != pref.Timezone.Value {
			tz := pref.Timezone.Value
			v.spec.Options.Timezone = &tz
			v.updateQuery(b, false)
		}
	}
}

func (v *DashboardView) render(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, dark bool, prefs controller.SettingsSnapshot, b *Business, sourceSettings func()) {
	var dash controller.Dashboard
	var sources controller.SourceSnapshot
	var prices controller.PricingSnapshot
	if b.Dashboard != nil {
		dash = b.Dashboard.Snapshot()
	}
	if b.Resources != nil {
		sources = b.Resources.SourceSnapshot()
		prices = b.Resources.PricingSnapshot()
	}
	if migration := dash.Events.ModelFilterMigration; v.spec.LegacyModel && migration != nil && v.spec.Events.Model != nil && migration.From == *v.spec.Events.Model {
		v.spec.LegacyModel = false
		v.spec.Events.Model = migration.To
		v.drillLabel = ""
		if migration.To != nil {
			v.drillLabel = *migration.To
			if dash.Summary.By == aggregate.ByModel {
				for _, g := range dash.Summary.DataGroups() {
					if g.Key == *migration.To {
						v.drillLabel = groupLabel(g, aggregate.ByModel)
						break
					}
				}
			}
		}
		v.storeFilters(b)
	}
	width, height := c.Size()
	margin := float32(32)
	if width <= 1100 {
		margin = 20
	}
	v.scroll.element(c.Key("scroll")).Label(m.UsageSummary()).Children(func() {
		ui.Column(c).Width(min(1200, width-2*margin)).AlignSelf(ui.Center).Padding(72, 0, 20).Gap(20).Children(func() {
			ui.Row(c.Key("headline")).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Text(c, m.UsageSummary()).Grow(1).FontSize(28).FontWeight(700).Role(ui.RoleHeading).Level(1)
				v.capsule(c.Key("capsule"), p, m, prefs, dash, b)
				components.Button(c, p, components.ButtonOptions{Label: m.Refresh(), Disabled: dash.Busy && !dash.LoadingMore, OnClick: func() { v.refresh(b) }})
			})
			v.filters(c.Key("filters"), p, m, lang, dash, b)
			v.notices(c.Key("notices"), p, m, dash, b, sources, prices, sourceSettings)
			colors := chartColors(p, prefs.TokenColors.Value)
			v.hero(c.Key("hero"), p, m, lang, dash, colors)
			by, title := dash.Summary.By, m.Trend()
			switch by {
			case aggregate.ByModel:
				title = m.ModelChart()
			case aggregate.ByProject:
				title = m.ProjectChart()
			case aggregate.ByAgent:
				title = m.AppChart()
			}
			trend := charts.PrepareTrend(c, &v.trend, charts.Options{
				By: by, Groups: dash.Summary.DataGroups(), Revision: dash.Query.QueryID, Label: title,
				Locale: displayLocale(lang), SeriesLabels: bucketLabels(m), Colors: colors, Dark: dark,
				GroupLabel: func(g aggregate.Group) string { return displayGroupLabel(g, by, m) },
			})
			if !trend.Empty() {
				components.Card(c.Key("chart"), p, components.CardOptions{Title: title}, func() {
					ui.Column(c).FillWidth().Background(p.SurfaceSolid).Radius(10).Border(1, p.Separator).
						Padding(8, 10).Children(func() { trend.Plot(c.Key("chart-plot")) })
				})
			} else if dash.Query.QueryID != "" && dash.SummaryError == nil && dash.Summary.Totals.SessionBalance.Total().IsZero() {
				components.Card(c.Key("empty"), p, components.CardOptions{}, func() {
					title, hint := m.EmptyUsage(), m.EmptyHint()
					if len(v.spec.Options.DisabledApps.Enabled(nil)) == 0 {
						title, hint = m.NoSourcesEnabled(), m.EnableSourcesHint()
					}
					ui.Text(c, title).FontSize(16).TextAlign(ui.Center).FillWidth()
					ui.Text(c, hint).FontSize(12).TextAlign(ui.Center).FillWidth().TextColor(p.TextSecondary)
				})
			}
			selection := v.selection
			if len(dash.Summary.DataGroups()) != 0 {
				v.aggregation(c.Key("aggregation"), p, m, lang, dark, dash, b, height)
			}
			if selection != v.selection && b.Dashboard != nil {
				// Row callbacks can change the label in this same render pass.
				dash = b.Dashboard.Snapshot()
			}
			if dash.Query.QueryID != "" || dash.EventsError != nil {
				v.details(c.Key("details"), p, m, lang, dark, dash, b, height)
			}
		})
	})
}

func (v *DashboardView) refresh(b *Business) {
	if b.OnManualRefresh != nil {
		b.OnManualRefresh()
	}
	if b.Resources != nil {
		b.Resources.ReadSourceStatus()
	}
	if b.Dashboard != nil {
		b.Dashboard.Refresh(controller.RefreshManual)
	}
}

func (v *DashboardView) capsule(c *ui.Context, p theme.Tokens, m locales.Messages, prefs controller.SettingsSnapshot, d controller.Dashboard, b *Business) {
	var s collectionstatus.Status
	if b.Collection != nil {
		s = b.Collection()
	}
	now := c.Now()
	if s.Phase == collectionstatus.Running && (v.lastRead.Phase != s.Phase || s.RunID != v.lastRead.RunID) ||
		v.lastRead.Phase != "" && s.RunID != v.lastRead.RunID {
		v.readUntil = now.Add(time.Second)
	}
	v.lastRead = s
	reading := s.Phase == collectionstatus.Running || now.Before(v.readUntil)
	if now.Before(v.readUntil) {
		c.After(v.readUntil.Sub(now))
	}
	label, ink := m.Updated(), p.Success
	spinner := false
	switch {
	case d.Preview != nil:
		label, ink, spinner = m.StartupPreview(), p.Info, true
	case d.Busy && !d.LoadingMore:
		label, ink, spinner = m.Refreshing(), p.Info, true
	case reading || (d.Summary.HistoryOnly && d.SummaryError == nil && s.Phase == collectionstatus.Idle):
		label, ink, spinner = m.Reading(), p.Info, true
	case s.Phase == collectionstatus.Failed:
		label, ink = m.ReadFailed(), p.Error
	case d.SummaryError != nil:
		label, ink = m.RefreshFailed(), p.Error
		if d.Query.QueryID != "" {
			label, ink = m.Stale(), p.Warning
		}
	case d.RefreshHint:
		label, ink = m.RefreshHint(), p.Info
		if d.ClockHint {
			label = m.RangeHint()
		}
	case s.HasWarnings:
		label, ink = m.PartialRead(), p.Warning
	case b.Collection == nil || s.Phase == "":
		label, ink = m.ReadUnknown(), p.TextMuted
	case d.Query.QueryID == "" && s.Phase == collectionstatus.Idle:
		label, ink = m.Loading(), p.TextMuted
	}
	interval := prefs.CollectInterval.Value
	if interval == 0 {
		interval = settings.DefaultCollectIntervalSecs
	}
	hint := m.AutoReadHint(format.Count(uint64(interval)))
	ui.Row(c).Role(ui.RoleStatus).Label(label).Description(hint).Tooltip(hint).Radius(999).Background(p.Fill).Height(28).
		Padding(0, 8).AlignItems(ui.Center).Gap(6).Children(func() {
		if spinner && !c.Preferences().ReduceMotion {
			ui.Spinner(c).Size(14, 14).TextColor(ink).AccessHidden(true)
		} else {
			ui.Box(c).Size(8, 8).Radius(4).Background(ink).AccessHidden(true)
		}
		ui.Text(c, label).SingleLine().TextColor(p.Text).FontSize(12)
	})
}

func (v *DashboardView) filters(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, d controller.Dashboard, b *Business) {
	selectedApp, selectedDim := 0, 0
	visible := append([]model.AgentKind{""}, v.spec.Options.DisabledApps.Enabled(nil)...)
	appItems := make([]components.Segment, len(visible))
	for i, id := range visible {
		label := appName(id)
		if i == 0 {
			label = m.AllApps()
		}
		symbol := agentIcons[id]
		appItems[i] = components.Segment{Label: label, Icon: func(c *ui.Context, ink ui.Color) {
			if glyph, ok := symbol.(*ui.SVG); ok && (id == "" || id == model.Codex) {
				ui.Icon(c, glyph).Size(18, 18).TextColor(ink).AccessHidden(true)
			} else {
				ui.Image(c, symbol).Size(18, 18).AccessHidden(true)
			}
		}}
		if v.spec.Options.Agent != nil && *v.spec.Options.Agent == id {
			selectedApp = i
		}
	}
	dimLabels := [4]string{m.ByDay(), m.ByModel(), m.ByProject(), m.ByApp()}
	dimItems := make([]components.Segment, 4)
	for i, d := range dimensions {
		dimItems[i] = components.Segment{Label: dimLabels[i]}
		if d == v.spec.Options.By {
			selectedDim = i
		}
	}
	ui.Column(c).Gap(8).FillWidth().Children(func() {
		components.Segmented(c.Key("apps"), p, components.SegmentedOptions{Label: m.Apps(), Selected: &selectedApp, Items: appItems, OnChange: func(i int) {
			v.spec.Options.Agent = nil
			if i != 0 {
				id := visible[i]
				v.spec.Options.Agent = &id
			}
			v.clearDrill()
			v.updateQuery(b, true)
		}})
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			loc, _, err := timeutil.ResolveTZ(v.spec.Options.Timezone)
			if err != nil {
				loc = time.UTC
			}
			components.DateRangePicker(c.Key("date"), p, components.DateRangePickerOptions{
				State: &v.date, Range: v.spec.Options.Range, Resolved: d.Summary.Range, Location: loc, Locale: displayLocale(lang),
				OnChange: func(r timeutil.QueryRangeOptions) { v.spec.Options.Range = r; v.clearDrill(); v.updateQuery(b, true) },
			}).Height(components.SegmentedHeight)
			components.Segmented(c.Key("dimensions"), p, components.SegmentedOptions{Label: m.Dimensions(), Selected: &selectedDim, Items: dimItems, OnChange: func(i int) {
				v.spec.Options.By = dimensions[i]
				v.clearDrill()
				v.updateQuery(b, true)
			}})
		})
	})
}

func (v *DashboardView) clearDrill() {
	v.spec.Events.Model, v.spec.Events.Project, v.spec.Events.Day = nil, nil, nil
	v.spec.LegacyModel = false
	v.drillLabel = ""
}

func (v *DashboardView) updateQuery(b *Business, save bool) {
	v.groupSelection++
	if b.Dashboard != nil {
		b.Dashboard.SetQuery(v.spec)
	}
	v.queryChanged(b, save)
}

func (v *DashboardView) updateDrill(b *Business) {
	if b.Dashboard != nil {
		b.Dashboard.SetEventFilter(v.spec.Events)
	}
	v.queryChanged(b, true)
}

func (v *DashboardView) queryChanged(b *Business, save bool) {
	v.selection++
	if b.OnQueryChange != nil {
		b.OnQueryChange(v.spec.Options)
	}
	if save {
		v.storeFilters(b)
	}
}

func (v *DashboardView) storeFilters(b *Business) {
	if b.Settings == nil {
		return
	}
	s := v.spec
	ver := uint32(1)
	saved := settings.ViewFilters{By: string(s.Options.By), Agent: "all", RollupsMode: string(s.Options.Rollups), ModelKeyVersion: &ver}
	if s.LegacyModel {
		saved.ModelKeyVersion = nil
	}
	if s.Options.Agent != nil {
		saved.Agent = string(*s.Options.Agent)
	}
	if r := s.Options.Range; r.Days != nil {
		saved.Preset = &settings.RangePreset{Kind: "days", Days: *r.Days}
	} else if r.RollingHours != nil {
		saved.Preset = &settings.RangePreset{Kind: "rolling", Hours: *r.RollingHours}
	} else if r.StartAt != nil {
		saved.Preset = &settings.RangePreset{Kind: "custom", Start: *r.StartAt, End: "now"}
		if r.EndAt != nil {
			saved.Preset.End = *r.EndAt
		}
	} else if r.From != nil && r.To != nil {
		saved.Preset = &settings.RangePreset{Kind: "custom", Start: *r.From + "T00:00", End: *r.To + "T23:59"}
	}
	for _, drill := range []struct {
		key    string
		target *string
	}{{"model", s.Events.Model}, {"project", s.Events.Project}, {"day", s.Events.Day}} {
		if drill.target != nil {
			saved.Drill = &settings.EventDrill{Type: drill.key, Key: *drill.target, Label: v.drillLabel}
			break
		}
	}
	b.Settings.SetViewFilters(saved)
}

func groupLabel(g aggregate.Group, by aggregate.GroupBy) string {
	if by == aggregate.ByAgent && g.Key == string(model.AntigravityIDE) {
		return model.AntigravityIDEName
	}
	if g.Label != nil && *g.Label != "" {
		return *g.Label
	}
	if by == aggregate.ByAgent {
		return appName(model.AgentKind(g.Key))
	}
	return g.Key
}

// Persist the source label and localize only the placeholder at render time.
// A real model named "unknown" has its own key, rates and drill-down.
func displayModelLabel(key, label string, m locales.Messages) string {
	if key == modelid.MissingKey || key == model.CodexUnknownModel && label == model.UnknownModel {
		return m.UnknownModel()
	}
	return label
}

func displayGroupLabel(g aggregate.Group, by aggregate.GroupBy, m locales.Messages) string {
	label := groupLabel(g, by)
	if by == aggregate.ByModel {
		return displayModelLabel(g.Key, label, m)
	}
	return label
}

func bucketLabels(m locales.Messages) [4]string {
	return [4]string{m.Input(), m.Output(), m.CacheWrite(), m.CacheRead()}
}
func chartColors(p theme.Tokens, pref [4]string) [4]ui.Color {
	out := p.Chart
	for i, raw := range pref {
		if raw != "" {
			out[i] = ui.Hex(raw)
		}
	}
	return out
}

func metricColumn(c *ui.Context, p theme.Tokens, label string, weight float32, value func()) {
	ui.Column(c).Grow(weight).Gap(2).Children(func() {
		ui.Text(c, label).FontSize(12).TextColor(p.TextSecondary)
		ui.Column(c).MinHeight(54).Justify(ui.Center).AlignItems(ui.Start).Children(value)
	})
}

func textMetric(c *ui.Context, p theme.Tokens, label, value, note string) {
	metricColumn(c, p, label, 1, func() {
		text := ui.Text(c, value).FontSize(26).FontWeight(600).FontFeatures("tnum")
		if note != "" {
			text.Tooltip(note)
		}
	})
}
func percentage(num, den bigint.BigUint) float64 {
	if den.IsZero() {
		return 0
	}
	value, _ := new(big.Rat).SetFrac(num.BigInt(), den.BigInt()).Float64()
	return value
}

func (v *DashboardView) hero(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, d controller.Dashboard, colors [4]ui.Color) {
	g := d.Summary.Totals
	hasResult := len(d.Summary.DataGroups()) != 0 || !g.SessionBalance.Total().IsZero()
	if d.Preview != nil {
		g, hasResult = *d.Preview, true
	}
	tokenText, requestText, rate := "—", "—", "—"
	var tokenUnit string
	prompt := totalInput(g.Tokens.Input, g.Tokens.CacheWrite, g.Tokens.CacheRead)
	if hasResult {
		raw := g.Tokens.Total().String()
		tokenText = format.GroupDecimalInteger(raw)
		tokenUnit = format.SummaryTokenUnit(raw, displayLocale(lang))
		if tokenUnit == "tokens" {
			tokenUnit = ""
		}
		if amount := g.SessionBalance.Total(); !amount.IsZero() {
			if tokenUnit != "" {
				tokenUnit += "\n"
			}
			tokenUnit += m.OpenCodeBalance(format.TokenCount(amount))
		}
		requestText = format.Count(g.Requests)
		if !prompt.IsZero() {
			rate = fmt.Sprintf("%.1f%%", 100*percentage(g.Tokens.CacheRead, prompt))
		}
	}
	components.Card(c, p, components.CardOptions{}, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(20).Children(func() {
			metricColumn(c, p, m.EstimatedCost(), 1.3, func() {
				if !hasResult {
					ui.Text(c, "—").FontSize(44).FontWeight(600).FontFeatures("tnum")
				} else {
					cost := groupCost(g, m, lang)
					cost.Scope, cost.FontSize = components.CostRange, 44
					components.CostPopover(c.Key("total-cost"), p, cost)
				}
			})
			metricDivider(c, p)
			textMetric(c, p, m.TotalTokens(), tokenText, tokenUnit)
			metricDivider(c, p)
			textMetric(c, p, m.Requests(), requestText, "")
			metricDivider(c, p)
			metricColumn(c, p, m.HitRate(), 1, func() {
				helpPopover(c.Key("hit-rate"), p, rate, m.HitRateHelp(), 26, false, func() { ui.Text(c, m.HitRateHelp()).FontSize(13) })
			})
		})
		if hasResult {
			buckets := [4]bigint.BigUint{g.Tokens.Input, g.Tokens.Output, g.Tokens.CacheWrite, g.Tokens.CacheRead}
			total := g.Tokens.Total()
			ui.Box(c).FillWidth().Height(6).Radius(3).Clip().Background(p.Fill).AccessHidden(true).
				Draw(func(painter *ui.Painter, r ui.Rect) {
					x := r.X
					for i, b := range buckets {
						w := r.W * float32(percentage(b, total))
						if w > 0 {
							painter.Fill(ui.Rect{X: x, Y: r.Y, W: w, H: r.H}, colors[i], 0)
							x += w
						}
					}
				})
			labels := bucketLabels(m)
			ui.Row(c).FillWidth().Gap(12).Children(func() {
				for i, b := range buckets {
					ui.Row(c).Grow(1).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Box(c).Size(8, 8).Radius(4).Background(colors[i]).AccessHidden(true)
						ui.Text(c, labels[i]+" "+format.LegendTokens(b.String(), displayLocale(lang))).
							FontSize(12).FontFeatures("tnum").TextColor(p.TextSecondary)
					})
				}
			})
		}
	})
}

func metricDivider(c *ui.Context, p theme.Tokens) { ui.Box(c).Size(1, 42).Background(p.Separator) }

type helpState struct{ pinned, open, ignoreHover, ignoreFocus bool }

func helpPopover(c *ui.Context, p theme.Tokens, label, description string, size float32, selectable bool, body func()) {
	anchor := ui.ButtonBase(c).Label(label).Description(description).Padding(0).
		AlignSelf(ui.Start).FocusRingColor(p.Accent)
	// Copy must target the selected label instead of the previous cell.
	if !selectable {
		anchor.KeepFocus()
	}
	var labelClick bool
	anchor.Children(func() {
		text := ui.Text(c, label).FontSize(size).FontWeight(600).FontFeatures("tnum")
		labelClick = selectable && components.SelectableLabelClicked(text)
	})
	s := ui.Local(anchor, "help", func() helpState { return helpState{} })
	h, f := anchor.Hovered(), anchor.Focused()
	s.ignoreHover = s.ignoreHover && h
	s.ignoreFocus = s.ignoreFocus && f
	dismiss := func() { *s = helpState{ignoreHover: h, ignoreFocus: f} }
	if anchor.Clicked() || labelClick {
		if s.pinned {
			dismiss()
			return
		}
		s.pinned = true
	}
	want := s.pinned || h && !s.ignoreHover || f && !s.ignoreFocus
	open := true
	if !want && !s.open {
		return
	}
	w, height := c.Size()
	panel := ui.PopoverBase(c, anchor, &open, func(e ui.Element) {
		e.Width(min(w-16, 480)).MaxHeight(height*.6).Radius(12).Material(theme.GlassSurface(p.SurfaceElevated, 16)).
			Border(1, p.PopoverStroke).Shadow(0, 12, 48, 0, p.CardShadow)
		ui.Scroll(c).Padding(12).Focusable().Label(description).MaxHeight(height * .6).Children(func() {
			ui.Column(c).FillWidth().Gap(8).Children(body)
		})
	})
	if !open || !want && !panel.Hovered() && !panel.FocusWithin() {
		dismiss()
		c.Invalidate()
		return
	}
	s.open = true
	anchor.Expanded(true).DescribedBy(panel)
}
