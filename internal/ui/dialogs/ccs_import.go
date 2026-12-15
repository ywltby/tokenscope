package dialogs

import (
	"strconv"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

// CCSImport is the inline confirmation step, not a modal. The caller owns
// the staged preview and may discard it without touching the history DB.
func CCSImport(c *ui.Context, p theme.Tokens, m locales.Messages, preview ccsimport.ImportPreview, busy bool,
	useSource, allowOverlap *bool, confirm, cancel func()) {
	n := func(v uint64) string { return strconv.FormatUint(v, 10) }
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, m.CcsPreview()).Role(ui.RoleHeading).Level(3).FontWeight(600)
		ui.Text(c, m.CcsPreviewCounts(n(preview.RequestsImportable), n(preview.RequestsSkippedOtherApp), n(preview.RequestsSkippedDuplicateOfProxy), n(preview.RequestsRejected)))
		ui.Text(c, m.CcsChanges(n(preview.WouldInsert), n(preview.WouldUpdate), n(preview.WouldUnchanged), n(preview.WouldConflict)))
		ui.Text(c, m.CcsNewTokens()+": "+preview.NetNewTokens.Total().String())
		ui.Text(c, m.CcsMergePreview(n(preview.WouldMerge), preview.WouldRemoveTokens.Total().String())).FillWidth()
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
