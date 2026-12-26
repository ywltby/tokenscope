package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/format"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

// Tables show all prompt tokens. Cache columns remain subsets and prices
// and charts continue to use the original mutually exclusive buckets.
func totalInput(input, write, read bigint.BigUint) bigint.BigUint {
	return input.Add(write).Add(read)
}

func usageCell(value bigint.BigUint, partial bool) string {
	if partial {
		if value.IsZero() {
			return "—"
		}
		return "≥" + format.TokenCount(value)
	}
	return format.TokenCount(value)
}

func decimalText(v *decimal.Decimal) string {
	if v == nil {
		return ""
	}
	return v.String()
}

func groupAmount(g *aggregate.Group) *decimal.Decimal {
	if g.TotalCostUSD == nil && g.HasEstimatedCost {
		return &g.CostUSD
	}
	return g.TotalCostUSD
}

func groupCost(g aggregate.Group, m locales.Messages, lang string) components.CostPopoverOptions {
	opts := components.CostPopoverOptions{Amount: decimalText(groupAmount(&g)), Partial: g.CostPartiallyUnknown, Locale: displayLocale(lang)}
	if g.HasEstimatedCost {
		label := m.RequestEstimate()
		switch g.CostDetail {
		case "rollup_only":
			label = m.RollupEstimate()
		case "mixed":
			// Recorded daily costs never contribute to the estimate.
			if g.SourceCostState != "full" {
				label = m.MixedEstimate()
			}
		}
		opts.Parts = append(opts.Parts, components.CostPart{Label: label, Amount: g.CostUSD.String()})
	}
	if g.SourceCostUSD != nil {
		label := m.HistoricalCost()
		switch g.SourceCostState {
		case "full":
			label = m.DailyCostsFull()
		case "partial":
			label = m.DailyCostsPartial()
		}
		opts.Parts = append(opts.Parts, components.CostPart{Label: label, Amount: g.SourceCostUSD.String()})
	} else if g.SourceCostState == "absent" {
		opts.Details = append(opts.Details, m.DailyCostsAbsent())
	}
	requests, rollups := g.UnpricedSources()
	if rollups {
		opts.Details = append(opts.Details, m.UnpricedDailyUsage())
	}
	if requests {
		opts.Details = append(opts.Details, m.UnpricedRequestUsage())
	}
	appendPriceAssumptions(&opts, m, g.CacheWriteSplitEstimated, g.CachePriceZeroEstimated)
	appendUnpricedBuckets(&opts, m, g.UnknownTokens)
	return opts
}

func appendPriceAssumptions(o *components.CostPopoverOptions, m locales.Messages, split, assumedZero bool) {
	if split {
		o.Details = append(o.Details, m.CacheWriteTierEstimate())
	}
	if assumedZero {
		o.Details = append(o.Details, m.CachePriceZeroEstimate())
	}
}

func appendUnpricedBuckets(o *components.CostPopoverOptions, m locales.Messages, b model.BigTokenCounts) {
	if n := b.Total(); !n.IsZero() {
		o.Details = append(o.Details, m.UnpricedTokens()+": "+format.TokenCount(n),
			m.UncachedInput()+" "+format.TokenCount(b.Input)+" · "+m.Output()+" "+format.TokenCount(b.Output)+" · "+m.CacheWrite()+" "+format.TokenCount(b.CacheWrite)+" · "+m.CacheRead()+" "+format.TokenCount(b.CacheRead))
	}
}

func (v *DashboardView) aggregation(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, dark bool, d controller.Dashboard, b *Business, height float32) {
	by := d.Summary.By
	title := m.Day()
	switch by {
	case aggregate.ByModel:
		title = m.Model()
	case aggregate.ByProject:
		title = m.Project()
	case aggregate.ByAgent:
		title = m.App()
	}
	groups := d.Summary.DataGroups()
	order := v.groupSort.rows(groups, by, d.Query.QueryID, lang, m)
	groupAt := func(i int) aggregate.Group { return groups[order[i]] }
	selectGroup := func(i int) {
		g := groupAt(i)
		v.clearDrill()
		key := g.Key
		switch by {
		case aggregate.ByAgent:
			if kind, err := model.ParseAgentKind(key); err == nil {
				v.spec.Options.Agent = &kind
			}
			v.updateQuery(b, true)
			return
		case aggregate.ByModel:
			v.spec.Events.Model = &key
			v.drillLabel = groupLabel(g, by)
		case aggregate.ByProject:
			v.spec.Events.Project = &key
			v.drillLabel = groupLabel(g, by)
		default:
			v.spec.Events.Day = &key
			v.drillLabel = groupLabel(g, by)
		}
		v.updateDrill(b)
	}
	columns := []string{title, m.Input(), m.Output(), m.CacheWrite(), m.CacheRead(), m.Requests(), m.Cost()}
	cell := func(g aggregate.Group, col int) string {
		switch col {
		case groupNameColumn:
			return displayGroupLabel(g, by, m)
		case groupInputColumn:
			return usageCell(totalInput(g.Tokens.Input, g.Tokens.CacheWrite, g.Tokens.CacheRead), g.PartialUsage)
		case groupOutputColumn:
			return usageCell(g.Tokens.Output, g.PartialUsage)
		case groupWriteColumn:
			return usageCell(g.Tokens.CacheWrite, g.PartialUsage)
		case groupReadColumn:
			return usageCell(g.Tokens.CacheRead, g.PartialUsage)
		case groupRequestsColumn:
			return format.Count(g.Requests)
		default:
			return format.Money(decimalText(groupAmount(&g)), format.Summary, displayLocale(lang))
		}
	}
	// Only a click on a data label should activate the row. The row itself
	// still handles the space between cells and keyboard navigation.
	draw := func(g aggregate.Group, col int, footer bool) bool {
		if col == groupCostColumn {
			costKey := "footer-cost"
			cost := groupCost(g, m, lang)
			if footer {
				cost.Scope = components.CostTableTotal
			} else {
				costKey = "data-cost/" + g.Key
			}
			components.CostPopover(c.Key(costKey), p, cost)
			return false
		}
		text := ui.Text(c, cell(g, col)).FillWidth().FontFeatures("tnum").TextAlign(ui.Center)
		if col == groupNameColumn {
			return components.SelectableLabelClicked(text)
		}
		return components.SelectableNumberClicked(text) && !footer
	}
	components.Card(c, p, components.CardOptions{Heading: func() {
		helpPopover(c.Key("heading"), p, m.Aggregation(), m.AggregationHelp(), 17, false, func() {
			ui.Text(c, m.CollectionStats()).FontWeight(600)
			for _, s := range d.Summary.Sources {
				ui.Text(c, m.CollectionCount(appName(s.Agent), format.Count(s.Stats.FilesScanned), format.Count(s.Stats.Events)))
			}
			ui.Text(c, m.AggregationHelp()).FontWeight(600)
			ui.Text(c, m.AggregateSemantics())
			for _, s := range d.Summary.Sources {
				if s.Agent == model.Qoder || s.Agent == model.QoderCN {
					ui.Text(c, m.SessionSemantics())
					break
				}
			}
		})
	}}, func() {
		for _, g := range groups {
			if g.PartialUsage {
				ui.Text(c, m.UnassignedUsage()).FillWidth().TextColor(p.TextSecondary)
				break
			}
		}
		components.ScrollTable(c.Key("groups"), &v.groupTable, components.ScrollTableOptions{
			Key: fmt.Sprintf("groups/%d", v.groupSelection), Label: m.Aggregation(), Revision: d.Query.QueryID, Columns: columns, Rows: len(groups),
			Dark: dark, MaxHeight: min(420, height*.58), ShowChevron: by != aggregate.ByModel, OnSelect: selectGroup,
			SortColumn: v.groupSort.column, SortDescending: v.groupSort.descending,
			OnSort: func(col int) {
				v.groupSort.toggle(col)
				v.groupSelection++
				c.Invalidate()
			},
			RowKey: func(i int) string { return "data/" + groupAt(i).Key }, RowLabel: func(i int) string { return cell(groupAt(i), groupNameColumn) },
			CellText: func(row, col int) string { return cell(groupAt(row), col) },
			Cell: func(row, col int) {
				if draw(groupAt(row), col, false) {
					selectGroup(row)
				}
			},
			Total: func(col int) {
				if col == groupNameColumn {
					ui.Text(c, m.AggregateTotal()).TextAlign(ui.Center).Selectable()
					return
				}
				draw(d.Summary.Totals, col, true)
			},
		})
	})
}

func (v *DashboardView) detailLabel(d controller.Dashboard, m locales.Messages) string {
	key := v.spec.Events.Model
	if key == nil {
		return v.drillLabel
	}
	if d.Summary.By == aggregate.ByModel && !d.SelectionPending && d.Events.QueryID == d.Summary.QueryID {
		current := d.Events.ModelKey
		if current == "" {
			current = *key
		}
		for _, g := range d.Summary.DataGroups() {
			if g.Key == current {
				return displayGroupLabel(g, aggregate.ByModel, m)
			}
		}
	}
	return displayModelLabel(*key, v.drillLabel, m)
}

func (v *DashboardView) details(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, dark bool, d controller.Dashboard, b *Business, height float32) {
	rows := d.Events.Rows
	columns := []string{m.Time(), m.App(), m.Model(), m.Project(), m.Input(), m.Output(), m.CacheWrite(), m.CacheRead(), m.Cost()}
	cell := func(row query.EventRow, col int) string {
		switch col {
		case 0:
			if row.Rollup != nil {
				return row.Rollup.Day + "\n" + m.DailyRollup()
			}
			if row.CoveredByRollup != nil {
				return row.TS + "\n" + m.Covered()
			}
			if row.Agent == model.Qoder || row.Agent == model.QoderCN {
				if row.SessionTotal != nil {
					return row.TS + "\n" + m.ModelRequests(format.Count(uint64(row.ObservedRequests)))
				}
				if row.ObservedRequests == 1 {
					return row.TS + "\n" + m.SessionSingle()
				}
				if row.ObservedRequests == 0 {
					return row.TS + "\n" + m.SessionMinimum()
				}
				return row.TS + "\n" + m.SessionRequests(format.Count(uint64(row.ObservedRequests)))
			}
			return row.TS
		case 1:
			if row.Rollup != nil {
				return appName(row.Agent) + " · CCS"
			}
			return appName(row.Agent)
		case 2:
			if row.Agent.HasModelLabel(row.Model, row.ModelMissing) {
				return row.Model
			}
			if row.ModelMissing {
				return m.UnknownModel()
			}
			if row.Rollup != nil && row.Rollup.Label != "" {
				return displayModelLabel(row.Model, row.Rollup.Label, m)
			}
			return row.Model
		case 3:
			if row.Rollup != nil {
				return "—"
			}
			return row.Project
		case 4:
			return usageCell(totalInput(row.Input, row.CacheWrite, row.CacheRead), row.PartialUsage)
		case 5:
			return usageCell(row.Output, row.PartialUsage)
		case 6:
			return usageCell(row.CacheWrite, row.PartialUsage)
		case 7:
			return usageCell(row.CacheRead, row.PartialUsage)
		default:
			return format.Money(eventCost(row, m, lang).Amount, format.Request, displayLocale(lang))
		}
	}
	components.Card(c, p, components.CardOptions{Title: m.Detail(), Actions: func() {
		if v.drillLabel != "" {
			label := v.detailLabel(d, m)
			ui.Text(c, label).MaxWidth(260).SingleLine().Tooltip(label)
			components.Button(c, p, components.ButtonOptions{Label: m.ClearFilter(), Kind: components.Text, OnClick: func() { v.clearDrill(); v.updateDrill(b) }})
		}
	}}, func() {
		maxHeight := min(420, height*.58)
		if d.SelectionPending {
			// Keep the space occupied by the old table while hiding its rows.
			pendingHeight := 32 + min(maxHeight, float32(len(rows))*40)
			ui.Row(c.Key("pending")).FillWidth().MinHeight(pendingHeight).Justify(ui.Center).AlignItems(ui.Center).Gap(8).Children(func() {
				if !d.Busy && (d.EventsError != nil || d.SummaryError != nil) {
					ui.Text(c, m.RefreshFailed()).Role(ui.RoleStatus).TextColor(p.Error)
					components.Button(c, p, components.ButtonOptions{Label: m.Retry(), OnClick: func() { b.Dashboard.RetryEvents() }})
					return
				}
				if !c.Preferences().ReduceMotion {
					ui.Spinner(c).Size(18, 18).TextColor(p.Info).AccessHidden(true)
				}
				ui.Text(c, m.Loading()).Role(ui.RoleStatus).Label(m.Loading()).TextColor(p.TextSecondary)
			})
			return
		}
		if len(rows) == 0 && !d.Busy {
			ui.Text(c, m.EmptyDetail()).TextColor(p.TextSecondary)
			return
		}
		status := ""
		if d.LoadingMore {
			status = m.Loading()
		}
		components.ScrollTable(c.Key("events"), &v.eventTable, components.ScrollTableOptions{
			Key: fmt.Sprintf("events/%d", v.selection), Label: m.Detail(), Revision: d.Query.QueryID, Status: status,
			Columns: columns, Rows: len(rows), Dark: dark, MaxHeight: maxHeight, RemoteMore: uint64(len(rows)) < d.Events.Total,
			RemoteBusy: d.Busy, RemoteBlocked: d.EventsError != nil, OnLoadMore: func() bool { return b.Dashboard != nil && b.Dashboard.LoadMore() != nil },
			RowKey:   func(i int) string { return rows[i].RowID },
			CellText: func(row, col int) string { return cell(rows[row], col) },
			Cell: func(i, col int) {
				row := rows[i]
				if col == 0 && len(row.RequestUsage) > 0 {
					helpPopover(c.Key("requests/"+row.RowID), p, cell(row, col), m.RequestUsage(), 13, true, func() {
						if row.SessionTotal != nil {
							ui.Text(c, m.FullSessionUsage()+" · "+usageText(m, *row.SessionTotal)).FillWidth().Selectable()
						}
						ui.Text(c, m.RequestUsage()).FontWeight(600)
						for offset := 0; offset < len(row.RequestUsage); offset += 32 {
							chunk := row.RequestUsage[offset:min(len(row.RequestUsage), offset+32)]
							ui.Text(c, requestUsageText(m, chunk, offset)).FillWidth().FontSize(13).FontFeatures("tnum").Selectable()
						}
					})
					return
				}
				if col == 3 && row.Agent == model.MiMo && row.Rollup == nil {
					detail := miMoWorkspace(row, m)
					helpPopover(c.Key("workspace/"+row.RowID), p, cell(row, col), detail, 13, true, func() {
						ui.Text(c, detail).FillWidth().Selectable()
					})
					return
				}
				if col == 8 {
					components.CostPopover(c.Key(row.RowID), p, eventCost(row, m, lang))
					return
				}
				text := ui.Text(c, cell(row, col)).FillWidth().FontFeatures("tnum").TextAlign(ui.Center)
				if col >= 4 {
					components.SelectableNumberClicked(text)
				} else {
					text.Selectable()
				}
			},
		})
	})
}

func usageText(m locales.Messages, counts model.TokenCounts) string {
	return fmt.Sprintf("%s %s · %s %s · %s %s · %s %s", m.Input(), format.Count(counts.PromptTokens()), m.Output(), format.Count(counts.Output), m.CacheWrite(), format.Count(counts.CacheWrite), m.CacheRead(), format.Count(counts.CacheRead))
}

func requestUsageText(m locales.Messages, rows []model.SessionRequest, offset int) string {
	var text strings.Builder
	for i, r := range rows {
		if i > 0 {
			text.WriteByte('\n')
		}
		id := r.Model
		if id == "" {
			id = m.UnknownModel()
		}
		fmt.Fprintf(&text, "%d · %s · ", offset+i+1, id)
		switch {
		case r.Known:
			text.WriteString(usageText(m, r.Counts()))
		case r.Prompt > 0:
			fmt.Fprintf(&text, "%s %s · %s —", m.Input(), format.Count(r.Prompt), m.Output())
		default:
			text.WriteString(m.UsageUnavailable())
		}
	}
	return text.String()
}

func miMoWorkspace(row query.EventRow, m locales.Messages) string {
	detail := m.MimoNoDirectory()
	if row.EventCWD != nil {
		switch row.CWDEvidence {
		case "direct":
			detail = m.MimoDirect(*row.EventCWD)
		case "previous":
			detail = m.MimoPrevious(*row.EventCWD)
		case "inherited":
			detail = m.MimoInherited(*row.EventCWD)
		}
	}
	if row.SessionInitialCWD != nil {
		detail += "\n" + m.MimoInitial(*row.SessionInitialCWD)
	}
	return detail
}

func eventCost(row query.EventRow, m locales.Messages, lang string) components.CostPopoverOptions {
	if r := row.Rollup; r != nil {
		g := aggregate.Group{CostUSD: r.CostUSD, TotalCostUSD: r.TotalCostUSD, SourceCostUSD: r.SourceCostUSD,
			HasEstimatedCost: r.HasEstimatedCost, CostPartiallyUnknown: r.CostPartiallyUnknown, UnknownPricing: r.UnknownPricing,
			UnknownTokens: r.UnknownTokens, CostDetail: r.CostDetail,
			CachePriceZeroEstimated: r.CachePriceZeroEstimated, CacheWriteSplitEstimated: r.CacheWriteSplitEstimated}
		if r.SourceCostState != nil {
			g.SourceCostState = *r.SourceCostState
		}
		if r.UnknownReason != nil {
			g.UnknownReason = *r.UnknownReason
		}
		o := groupCost(g, m, lang)
		o.Details = append(o.Details, m.DailyOnly(), r.Day+" · "+r.SourceTZ)
		return o
	}
	o := components.CostPopoverOptions{Amount: decimalText(row.CostUSD), Locale: displayLocale(lang)}
	if row.CostBreakdown == nil && row.CostUSD == nil {
		appendUnpricedBuckets(&o, m, model.BigTokenCounts{Input: row.Input, Output: row.Output, CacheWrite: row.CacheWrite, CacheRead: row.CacheRead})
	}
	if d := row.CostBreakdown; d != nil {
		o.Partial = !d.Complete && row.CostUSD != nil
		appendPriceAssumptions(&o, m, d.CacheWriteSplitEstimated, d.CachePriceZeroEstimated)
		if n := d.Unknown.Total(); !n.IsZero() {
			o.Details = append(o.Details, m.UnpricedTokens()+": "+format.TokenCount(n))
		}
		if x := d.Matched; x != nil {
			selection := m.PricingHighestFallback()
			if x.Official {
				selection = m.PricingOfficialReference()
			}
			o.Details = append(o.Details, x.RawKey+" · "+x.Source, selection)
			for _, p := range []*string{x.Channel, x.ScheduleLabel, x.ScheduleTimezone, d.SegmentLabel, d.ExcludedCandidateWarning} {
				if p != nil && *p != "" {
					o.Details = append(o.Details, *p)
				}
			}
		}
		for _, line := range d.Lines {
			if line.Tokens.IsZero() {
				continue
			}
			label := m.UncachedInput()
			switch line.Kind {
			case pricing.CostOutput:
				label = m.Output()
			case pricing.CostCacheWrite:
				label = m.CacheWrite()
			case pricing.CostCacheWrite5m:
				label = m.CacheWrite() + " (5m)"
			case pricing.CostCacheWrite1h:
				label = m.CacheWrite() + " (1h)"
			case pricing.CostCacheRead:
				label = m.CacheRead()
			}
			if !line.Priced {
				o.Details = append(o.Details, label+" "+format.TokenCount(line.Tokens)+" · "+m.Unknown())
				continue
			}
			if line.RateKind == pricing.RateSameAsInput {
				o.Details = append(o.Details, label+" · "+m.SameAsInput())
			}
			if line.RateKind == pricing.RateAssumedZero {
				label += " · " + m.PriceAssumedZero()
			}
			o.Formulas = append(o.Formulas, components.CostFormula{Label: label, Tokens: line.Tokens.String(), UnitPrice: decimalText(line.UnitPrice), Subtotal: line.Subtotal.String()})
		}
	}
	return o
}
