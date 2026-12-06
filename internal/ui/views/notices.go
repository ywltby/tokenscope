package views

import (
	"strconv"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func noticeOpts(m locales.Messages, items []components.Notice, inline bool) components.NoticeOptions {
	return components.NoticeOptions{Inline: inline, Items: items, Labels: components.NoticeLabels{
		Expand: m.NoticeExpand(), Collapse: m.NoticeCollapse(), Count: func(n int) string { return " · " + m.NoticeMore(strconv.Itoa(n)) },
	}}
}
func sourceNotices(m locales.Messages, rows []report.SourceStatus) []components.Notice {
	var out []components.Notice
	for _, row := range rows {
		app := appName(row.Agent)
		for _, f := range row.RepresentativeFirstDiagnostics() {
			var msg string
			switch f.Kind {
			case report.FaultMissing:
				msg = m.SourceMissing(app, f.Path)
			case report.FaultUnreadable:
				msg = m.SourceUnreadable(app, f.Path)
			case report.FaultNotDirectory:
				msg = m.SourceNotDir(app, f.Path)
			case report.FaultRootConflict:
				msg = m.SourceRootConflict(app, f.Path, f.Peer)
			case report.FaultFileConflict:
				msg = m.SourceFileConflict(app, f.Path, f.Peer)
			default:
				continue
			}
			out = append(out, components.Notice{Text: msg, Severity: components.NoticeWarning})
		}
	}
	return out
}
func priceNotice(m locales.Messages, s controller.PricingSnapshot, res *controller.Resources) []components.Notice {
	if res == nil {
		return nil
	}
	fail := false
	for _, out := range s.SyncOutcomes {
		fail = fail || out.Err != nil
	}
	sync := components.NoticeAction{Label: m.SyncPricing(), Disabled: s.Syncing, Run: func() { res.SyncPricing() }}
	read := components.NoticeAction{Label: m.Retry(), Disabled: s.Loading, Run: func() { res.ReadPricingStatus() }}
	switch {
	case s.ReadError != nil:
		return []components.Notice{{Text: m.PriceReadError() + " · " + s.ReadError.Error(), Severity: components.NoticeError, Actions: []components.NoticeAction{read}}}
	case s.SyncPartiallyFailed():
		sync.Label = m.Retry()
		return []components.Notice{{Text: m.PricePartial(), Severity: components.NoticeWarning, Actions: []components.NoticeAction{sync}}}
	case fail:
		sync.Label = m.Retry()
		return []components.Notice{{Text: m.PriceFailed(), Severity: components.NoticeError, Actions: []components.NoticeAction{sync}}}
	case s.Status != nil && !s.Status.HasAnyPricing:
		return []components.Notice{{Text: m.PriceMissing(), Severity: components.NoticeWarning, Actions: []components.NoticeAction{sync}}}
	case s.Status != nil && s.Status.NeedsSync:
		return []components.Notice{{Text: m.PriceRecommend(), Severity: components.NoticeInfo, Actions: []components.NoticeAction{sync}}}
	default:
		return nil
	}
}
func (v *DashboardView) notices(c *ui.Context, p theme.Tokens, m locales.Messages, d controller.Dashboard, b *Business, source controller.SourceSnapshot, price controller.PricingSnapshot, goSources func()) {
	items := sourceNotices(m, source.Rows)
	for i := range items {
		items[i].Actions = []components.NoticeAction{{Label: m.GoSettings(), Run: goSources}}
	}
	if source.ReadError != nil && b.Resources != nil {
		items = append(items, components.Notice{Text: m.SourceReadError() + " · " + source.ReadError.Error(), Severity: components.NoticeError,
			Actions: []components.NoticeAction{{Label: m.Retry(), Run: func() { b.Resources.ReadSourceStatus() }}}})
	}
	if d.SummaryError != nil || d.EventsError != nil {
		err := d.SummaryError
		if err == nil {
			err = d.EventsError
		}
		items = append(items, components.Notice{Text: m.RefreshFailed() + " · " + err.Error(), Severity: components.NoticeError,
			Actions: []components.NoticeAction{{Label: m.Retry(), Run: func() { b.Dashboard.RetryEvents() }}}})
	}
	if b.Collection != nil {
		s := b.Collection()
		if s.Phase == collectionstatus.Failed && s.Error != nil {
			items = append(items, components.Notice{Text: m.ReadFailed() + " · " + *s.Error, Severity: components.NoticeError,
				Actions: []components.NoticeAction{{Label: m.Retry(), Run: func() { v.refresh(b) }}}})
		}
	}
	setRollups := func(mode report.RollupsMode) { v.spec.Options.Rollups = mode; v.clearDrill(); v.updateQuery(b, true) }
	coverage := d.Summary.RollupCoverage
	detailAction := components.NoticeAction{Label: m.DetailOnly(), Run: func() { setRollups(report.DetailOnly) }}
	if coverage.TimezoneMismatch != nil {
		items = append(items, components.Notice{Text: m.RollupZoneMismatch(), Severity: components.NoticeWarning, Actions: []components.NoticeAction{detailAction}})
	}
	if coverage.RollupsExcludedForInstantRange {
		items = append(items, components.Notice{Text: m.RollupInstant(), Severity: components.NoticeInfo})
	}
	if v.spec.Options.Rollups == report.DetailOnly {
		items = append(items, components.Notice{Text: m.DetailOnlyNote(), Actions: []components.NoticeAction{{Label: m.RestoreRollups(), Run: func() { setRollups(report.RollupsAuto) }}}})
	}
	for _, warn := range d.Summary.Warnings {
		items = append(items, components.Notice{Text: warn, Severity: components.NoticeWarning})
	}
	if coverage.RollupBuckets > 0 {
		items = append(items, components.Notice{Text: m.DailyOnly()})
	}
	items = append(items, priceNotice(m, price, b.Resources)...)
	components.NoticeBar(c, p, noticeOpts(m, items, false))
}
