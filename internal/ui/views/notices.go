package views

import (
	"errors"
	"slices"
	"strconv"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/format"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/netproxy"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func noticeOpts(m locales.Messages, items []components.Notice, inline bool) components.NoticeOptions {
	return components.NoticeOptions{Inline: inline, Items: items, Labels: components.NoticeLabels{
		Expand: m.NoticeExpand(), Collapse: m.NoticeCollapse(), Count: func(n int) string { return " · " + m.NoticeMore(format.GroupDecimalInteger(strconv.Itoa(n))) },
	}}
}
func sourceNotices(m locales.Messages, rows []report.SourceStatus) []components.Notice {
	var out []components.Notice
	for _, row := range rows {
		app := appName(row.Agent)
		for _, f := range row.RepresentativeFirstDiagnostics() {
			var msg string
			switch f.Kind {
			case report.FaultLegacyIDEUnavailable:
				msg = m.LegacyIDEUnavailable(model.AntigravityIDEName)
			case report.FaultMissing:
				msg = m.SourceMissing(app, f.Path)
				if row.Agent == model.ZCode || row.Agent == model.MiMo || row.Agent == model.OpenCode {
					msg = m.SourceDatabaseMissing(app, f.Path)
				}
			case report.FaultUnreadable:
				msg = m.SourceUnreadable(app, f.Path)
				if row.Agent == model.ZCode || row.Agent == model.MiMo || row.Agent == model.OpenCode {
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
			case report.FaultMiMoPending:
				msg = m.MimoPending(format.Count(f.Actual))
			case report.FaultMiMoMalformed:
				msg = m.MimoMalformed(format.Count(f.Actual))
			case report.FaultMiMoUsageMissing:
				msg = m.MimoUsageMissing(format.Count(f.Actual))
			case report.FaultMiMoUsageNegative:
				msg = m.MimoUsageNegative(format.Count(f.Actual))
			case report.FaultMiMoUsageInvalid:
				msg = m.MimoUsageInvalid(format.Count(f.Actual))
			case report.FaultMiMoUsageOverflow:
				msg = m.MimoUsageOverflow(format.Count(f.Actual))
			case report.FaultMiMoUsageTotal:
				msg = m.MimoUsageTotal(format.Count(f.Actual))
			case report.FaultMiMoForks:
				msg = m.MimoForks(format.Count(f.Actual))
			case report.FaultMiMoUnverified:
				msg = m.MimoUnverified(format.Count(f.Actual))
			case report.FaultMiMoMax:
				msg = m.MimoMax(format.Count(f.Actual))
			case report.FaultMiMoDirs:
				msg = m.MimoDirs(format.Count(f.Actual))
			case report.FaultMiMoModels:
				msg = m.MimoModels(format.Count(f.Actual))
			case report.FaultMiMoRetained:
				msg = m.MimoRetained(format.Count(f.Actual))
			case report.FaultMiMoRepeated:
				msg = m.MimoRepeated(format.Count(f.Actual))
			case report.FaultMiMoConflicts:
				msg = m.MimoConflicts(format.Count(f.Actual))
			case report.FaultMiMoInvalid:
				msg = m.MimoInvalid(f.Path)
			case report.FaultMiMoLimit:
				actual, limit := format.Count(f.Actual), format.Count(f.Limit)
				switch f.Unit {
				case "bytes":
					msg = m.MimoLimitBytes(actual, limit, f.Path)
				case "events":
					msg = m.MimoLimitEvents(actual, limit, f.Path)
				case "row_bytes":
					msg = m.MimoLimitRow(actual, limit, f.Path)
				default:
					msg = m.MimoLimit(f.Path)
				}
			case report.FaultMiMoEnvIgnored:
				msg = m.MimoEnvIgnored(f.Path)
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
					actual, limit := format.Count(f.Actual), format.Count(f.Limit)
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
				msg = m.ZcodeLegacySession(format.Count(f.Actual), f.Path)
			case report.FaultZCodePartial:
				msg = m.ZcodePartial(f.Path)
			case report.FaultOpenCodeEnvIgnored:
				msg = m.OpenCodeEnvIgnored(f.Path)
			case report.FaultOpenCodeLimit:
				msg = m.OpenCodeLimit(f.Path)
			case report.FaultOpenCodeRead:
				msg = m.OpenCodeRead(f.Path)
			case report.FaultOpenCodePartial:
				msg = m.OpenCodePartial(f.Path)
			case report.FaultOpenCodeCoverage:
				msg = m.OpenCodeCoverage(f.Path)
			case report.FaultOpenCodeConflict:
				msg = m.OpenCodeConflict(f.Path)
			case report.FaultQoderKeyMissing:
				msg = m.QoderKeyMissing(app, f.Path)
			case report.FaultQoderDecryption:
				msg = m.QoderDecryption(app, f.Path)
			case report.FaultQoderMalformed:
				msg = m.QoderMalformed(app, f.Path)
			case report.FaultQoderProjectRoot:
				msg = m.QoderProjectRoot(app, f.Path)
			case report.FaultQoderAmbiguous:
				msg = m.QoderAmbiguous(app, f.Path)
			case report.FaultQoderConflict:
				msg = m.QoderConflict(app, f.Path)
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
	return sourceNotices(m, withDatabaseFaults(rows, model.ZCode, frozen, revision))
}

func withDatabaseFaults(rows []report.SourceStatus, app model.AgentKind, frozen []report.SourceFault, revision uint64) []report.SourceStatus {
	if revision == 0 {
		return rows
	}
	for i, row := range rows {
		if row.Agent != app {
			continue
		}
		// The frozen result has the complete runtime diagnoses for its round.
		latest := row.ZCodeRuntimeRevision
		switch app {
		case model.MiMo:
			latest = row.MiMoRuntimeRevision
		case model.OpenCode:
			latest = row.OpenCodeRuntimeRevision
		case model.Qoder, model.QoderCN:
			latest = row.QoderRuntimeRevision
		}
		if !row.Enabled || latest > revision {
			return rows
		}
		diagnostics := make([]report.SourceFault, 0, len(row.Diagnostics)+len(frozen))
		for _, f := range row.Diagnostics {
			if !f.Kind.IsZCodeRuntime() && !f.Kind.IsMiMoRuntime() && !f.Kind.IsQoderRuntime() && !f.Kind.IsOpenCodeRuntime() {
				diagnostics = append(diagnostics, f)
			}
		}
		display := slices.Clone(rows)
		display[i].Diagnostics = append(diagnostics, frozen...)
		return display
	}
	return append(slices.Clone(rows), report.SourceStatus{Agent: app, Diagnostics: frozen})
}

func priceNotice(m locales.Messages, s controller.PricingSnapshot, res *controller.Resources) []components.Notice {
	if res == nil {
		return nil
	}
	fail := false
	var hint string
	for _, out := range s.SyncOutcomes {
		switch {
		case errors.Is(out.Err, netproxy.ErrEnvironment):
			hint = m.ProxyEnvProblem()
		case errors.Is(out.Err, netproxy.ErrSystem):
			hint = m.ProxySystemProblem()
		case errors.Is(out.Err, netproxy.ErrInvalid), errors.Is(out.Err, netproxy.ErrConnection):
			hint = m.ProxyProblem()
		}
		fail = fail || out.Err != nil
	}
	if hint != "" {
		hint = " " + hint
	}
	sync := components.NoticeAction{Label: m.SyncPricing(), Disabled: s.Syncing, Run: func() { res.SyncPricing() }}
	read := components.NoticeAction{Label: m.Retry(), Disabled: s.Loading, Run: func() { res.ReadPricingStatus() }}
	switch {
	case s.ReadError != nil:
		return []components.Notice{{Text: m.PriceReadError() + " · " + s.ReadError.Error(), Severity: components.NoticeError, Actions: []components.NoticeAction{read}}}
	case s.SyncPartiallyFailed():
		sync.Label = m.Retry()
		return []components.Notice{{Text: m.PricePartial() + hint, Severity: components.NoticeWarning, Actions: []components.NoticeAction{sync}}}
	case fail:
		sync.Label = m.Retry()
		return []components.Notice{{Text: m.PriceFailed() + hint, Severity: components.NoticeError, Actions: []components.NoticeAction{sync}}}
	case s.Status != nil && !s.Status.HasAnyPricing:
		return []components.Notice{{Text: m.PriceMissing(), Severity: components.NoticeWarning, Actions: []components.NoticeAction{sync}}}
	case s.Status != nil && s.Status.NeedsSync:
		return []components.Notice{{Text: m.PriceRecommend(), Severity: components.NoticeInfo, Actions: []components.NoticeAction{sync}}}
	default:
		return nil
	}
}
func (v *DashboardView) notices(c *ui.Context, p theme.Tokens, m locales.Messages, d controller.Dashboard, b *Business, source controller.SourceSnapshot, price controller.PricingSnapshot, goSources func()) {
	rows := withDatabaseFaults(source.Rows, model.MiMo, d.Summary.MiMoDiagnostics, d.Summary.MiMoRuntimeRevision)
	rows = withDatabaseFaults(rows, model.Qoder, d.Summary.QoderDiagnostics, d.Summary.QoderRuntimeRevision)
	rows = withDatabaseFaults(rows, model.QoderCN, d.Summary.QoderCNDiagnostics, d.Summary.QoderCNRuntimeRevision)
	rows = withDatabaseFaults(rows, model.OpenCode, d.Summary.OpenCodeDiagnostics, d.Summary.OpenCodeRuntimeRevision)
	items := dashboardSourceNotices(m, rows, d.Summary.ZCodeDiagnostics, d.Summary.ZCodeRuntimeRevision)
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
		same := func(f report.SourceFault) bool { return f.WarningText == warn }
		if warn == report.LegacyIDEUnavailable {
			if slices.ContainsFunc(source.Rows, func(row report.SourceStatus) bool {
				return slices.ContainsFunc(row.Diagnostics, same)
			}) {
				continue
			}
			warn = m.LegacyIDEUnavailable(model.AntigravityIDEName)
		}
		if !slices.ContainsFunc(d.Summary.ZCodeDiagnostics, same) && !slices.ContainsFunc(d.Summary.MiMoDiagnostics, same) &&
			!slices.ContainsFunc(d.Summary.QoderDiagnostics, same) && !slices.ContainsFunc(d.Summary.QoderCNDiagnostics, same) && !slices.ContainsFunc(d.Summary.OpenCodeDiagnostics, same) {
			items = append(items, components.Notice{Text: warn, Severity: components.NoticeWarning})
		}
	}
	if coverage.RollupBuckets > 0 && d.Summary.Totals.CostDetail == "rollup_only" && v.spec.Options.Rollups != report.DetailOnly {
		items = append(items, components.Notice{Text: m.DailyOnly()})
	}
	items = append(items, priceNotice(m, price, b.Resources)...)
	components.NoticeBar(c, p, noticeOpts(m, items, false))
}
