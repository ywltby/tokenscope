package dialogs

import (
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/format"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

// CCSImport is the inline confirmation step, not a modal. The caller owns
// the staged preview and may discard it without touching the history DB.
func CCSImport(c *ui.Context, p theme.Tokens, m locales.Messages, preview ccsimport.ImportPreview, busy bool,
	useSource, allowOverlap *bool, confirm, cancel func()) {
	n := format.Count
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, m.CcsPreview()).Role(ui.RoleHeading).Level(3).FontWeight(600)
		ui.Text(c, m.CcsPreviewCounts(n(preview.RequestsImportable), n(preview.RequestsSkippedOtherApp), n(preview.RequestsSkippedDuplicateOfProxy), n(preview.RequestsRejected)))
		ui.Text(c, m.CcsChanges(n(preview.WouldInsert), n(preview.WouldUpdate), n(preview.WouldUnchanged), n(preview.WouldConflict)))
		ui.Text(c, m.CcsNewTokens()+": "+format.TokenCount(preview.NetNewTokens.Total()))
		ui.Text(c, m.CcsMergePreview(n(preview.WouldMerge), format.TokenCount(preview.WouldRemoveTokens.Total()))).FillWidth()
		CCSCorrections(c, m, m.CcsCorrectionPreview, preview.WouldCorrect, preview.WouldIncreaseTokens, preview.WouldDecreaseTokens)
		ui.Text(c, m.CcsRollups(n(preview.RollupsNew), n(preview.RollupsUnchanged), n(preview.RollupsConflicting), n(preview.RollupsRejected)))
		if preview.WouldConflict > 0 || preview.RollupsConflicting > 0 {
			ui.Checkbox(c.Key("use-source"), useSource, m.CcsSourceWins()).Disabled(busy)
		}
		if preview.WouldOverlap > 0 {
			ui.Text(c, m.CcsOverlap(n(preview.WouldOverlap)))
			ui.Checkbox(c.Key("accept-overlap"), allowOverlap, m.CcsOverlapOK()).Disabled(busy)
		}
		ui.Text(c, m.CcsSnapshot()).FontSize(12).TextColor(p.TextSecondary)
		dialogActions(c, func() {
			components.Button(c, p, components.ButtonOptions{Label: m.Cancel(), Disabled: busy, OnClick: cancel})
			components.Button(c, p, components.ButtonOptions{Label: m.CcsConfirm(), Kind: components.Primary, Disabled: busy, OnClick: confirm})
		})
	})
}

// CCSCorrections gives the preview and receipt the same signed breakdown.
func CCSCorrections(c *ui.Context, m locales.Messages, heading func(string, string) string, count uint64, inc, dec model.BigTokenCounts) {
	if count == 0 {
		return
	}
	delta := func(plus, minus bigint.BigUint) string {
		if n, ok := plus.Sub(minus); ok {
			if n.IsZero() {
				return "0"
			}
			return "+" + format.TokenCount(n)
		}
		n, _ := minus.Sub(plus)
		return "−" + format.TokenCount(n)
	}
	ui.Text(c, heading(format.Count(count), delta(inc.Total(), dec.Total()))).FillWidth().Role(ui.RoleStatus)
	ui.Text(c, m.CcsCorrectionBuckets(delta(inc.Input, dec.Input), delta(inc.Output, dec.Output),
		delta(inc.CacheWrite, dec.CacheWrite), delta(inc.CacheRead, dec.CacheRead))).FillWidth()
}
