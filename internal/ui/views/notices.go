package views

import (
	"slices"
	"strconv"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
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
				if row.Agent == model.ZCode {
					msg = m.SourceDatabaseMissing(app, f.Path)
				}
			case report.FaultUnreadable:
				msg = m.SourceUnreadable(app, f.Path)
				if row.Agent == model.ZCode {
					msg = m.SourceDatabaseUnreadable(app, f.Path)
				}
			case report.FaultNotFile:
				msg = m.SourceNotFile(app, f.Path)
			case report.FaultCodeBuddyEnvIgnored:
				msg = m.CodebuddyEnvIgnored(f.Path)
			case report.FaultDeepSeekHarnessEnvIgnored:
				msg = m.DshEnvIgnored(f.Path)
			case report.FaultDeepSeekHarnessSQLiteUnsupported:
				msg = m.DshSqliteUnsupported(f.Path)
			case report.FaultZCodeEnvIgnored:
				msg = m.ZcodeEnvIgnored(f.Path)
			case report.FaultZCodeEnvPreference:
				msg = m.ZcodeEnvPreference(f.Path)
			case report.FaultZCodeBusy:
				msg = m.ZcodeBusy(f.Path)
			case report.FaultZCodeNoLedger:
				msg = m.ZcodeNoLedger(f.Path)
			case report.FaultZCodeLimit:
				msg = m.ZcodeLimit(f.Path)
				if f.Actual > 0 && f.Limit > 0 {
					actual, limit := strconv.FormatUint(f.Actual, 10), strconv.FormatUint(f.Limit, 10)
					switch f.Unit {
					case "bytes":
						msg = m.ZcodeLimitBytes(actual, limit, f.Path)
					case "events":
						msg = m.ZcodeLimitEvents(actual, limit, f.Path)
					}
				}
			case report.FaultZCodeInvalid:
				msg = m.ZcodeInvalid(f.Path)
			case report.FaultZCodeConflict:
				msg = m.ZcodeConflict(f.Path)
			case report.FaultZCodeLegacySession:
				msg = m.ZcodeLegacySession(strconv.FormatUint(f.Actual, 10), f.Path)
			case report.FaultZCodePartial:
				msg = m.ZcodePartial(f.Path)
			case report.FaultNotDirectory:
				msg = m.SourceNotDir(app, f.Path)
			case report.FaultRootConflict:
				msg = m.SourceRootConflict(app, f.Path, f.Peer)
			case report.FaultFileConflict:
				msg = m.SourceFileConflict(app, f.Path)
			default:
				continue
			}
			out = append(out, components.Notice{Text: msg, Severity: components.NoticeWarning})
		}
	}
	return out
}

// A later collection replaces earlier run-time diagnoses even when the
// later result is empty. Discovery diagnoses still come from source status.
func dashboardSourceNotices(m locales.Messages, rows []report.SourceStatus, frozen []report.SourceFault, revision uint64) []components.Notice {
	if revision == 0 {
		return sourceNotices(m, rows) // query did not cover ZCode
	}
	for i, row := range rows {
		if row.Agent != model.ZCode {
			continue
		}
		// The frozen result has the complete runtime diagnoses for its round.
		if !row.Enabled || row.ZCodeRuntimeRevision > revision {
			return sourceNotices(m, rows)
		}
		diagnostics := make([]report.SourceFault, 0, len(row.Diagnostics)+len(frozen))
		for _, f := range row.Diagnostics {
			if !f.Kind.IsZCodeRuntime() {
				diagnostics = append(diagnostics, f)
			}
		}
		display := slices.Clone(rows)
		display[i].Diagnostics = append(diagnostics, frozen...)
		return sourceNotices(m, display)
	}
	return append(sourceNotices(m, rows), sourceNotices(m, []report.SourceStatus{{Agent: model.ZCode, Diagnostics: frozen}})...)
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
	items := dashboardSourceNotices(m, source.Rows, d.Summary.ZCodeDiagnostics, d.Summary.ZCodeRuntimeRevision)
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
	if d.Summary.AmbiguousClaudeProxies != 0 {
		items = append(items, components.Notice{Text: m.ClaudeProxyUncertain(), Severity: components.NoticeWarning})
	}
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
	for i, warn := range d.Summary.Warnings {
		if d.Summary.WarningCoveredBySource(i, source.Rows) {
			continue
		}
		if !slices.ContainsFunc(d.Summary.ZCodeDiagnostics, func(f report.SourceFault) bool { return f.WarningText == warn }) {
			items = append(items, components.Notice{Text: warn, Severity: components.NoticeWarning})
		}
	}
	if coverage.RollupBuckets > 0 && d.Summary.Totals.CostDetail == "rollup_only" && v.spec.Options.Rollups != report.DetailOnly {
		items = append(items, components.Notice{Text: m.DailyOnly()})
	}
	items = append(items, priceNotice(m, price, b.Resources)...)
	components.NoticeBar(c, p, noticeOpts(m, items, false))
}
