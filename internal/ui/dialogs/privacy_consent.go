// Package dialogs renders native, offline TokenScope dialogs.
package dialogs

import (
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

type LegalDocument uint8

const (
	Policy LegalDocument = iota
	Terms
)

var legalParagraphs = [2][]string{
	strings.Split(strings.TrimSpace(privacy.PolicyMarkdown()), "\n\n"),
	strings.Split(strings.TrimSpace(privacy.TermsMarkdown()), "\n\n"),
}

// LegalBody renders the embedded authoritative text with no URL handler or
// remote images. The text scrolls independently of the dialog actions.
func LegalBody(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, doc LegalDocument) {
	if strings.HasPrefix(lang, "en") {
		ui.Text(c, m.LegalAuthority()).FontSize(12).TextColor(p.TextSecondary)
	}
	_, height := c.Size()
	ui.Scroll(c.Key(doc)).Height(min(365, height*.49)).FillWidth().Clip().Focusable().
		Label(legalLabel(m, doc)).Children(func() {
		ui.Column(c).FillWidth().Gap(10).Padding(4, 12, 4, 4).Selectable().Children(func() {
			for _, block := range legalParagraphs[doc] {
				line := strings.TrimLeft(block, "# ")
				e := ui.Text(c, line).FillWidth()
				if strings.HasPrefix(block, "#") {
					e.FontWeight(600).Role(ui.RoleHeading).Level(3)
				}
			}
		})
	})
}

func legalLabel(m locales.Messages, doc LegalDocument) string {
	if doc == Terms {
		return m.LicenseAgreement()
	}
	return m.PrivacyPolicy()
}

func PrivacyConsent(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, doc *int, busy bool, onAccept, onExit func()) {
	width, _ := c.Size()
	ui.Column(c).Width(min(640, width-40)).Padding(24).Gap(12).Center().
		Label(m.PrivacyPolicy()).Role(ui.RoleDialog).
		Material(theme.GlassSurface(p.SurfaceElevated, 16)).Radius(12).Border(1, p.PopoverStroke).
		Shadow(0, 12, 48, 0, p.CardShadow).Children(func() {
		notice := m.PairedConsent(strconv.Itoa(int(settings.PrivacyPolicyRevision)))
		ui.Text(c, notice).FontWeight(600).FontSize(16)
		components.Segmented(c.Key("legal-tabs"), p, components.SegmentedOptions{
			Selected: doc, Label: notice,
			Items: []components.Segment{{Label: m.PrivacyPolicy()}, {Label: m.LicenseAgreement()}},
		})
		LegalBody(c, p, m, lang, LegalDocument(*doc))
		ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
			components.Button(c, p, components.ButtonOptions{Label: m.DeclineExit(), OnClick: onExit})
			components.Button(c, p, components.ButtonOptions{Label: m.AcceptConsent(), Kind: components.Primary, Disabled: busy, OnClick: onAccept})
		})
	})
}

func ShowLegal(c *ui.Context, p theme.Tokens, m locales.Messages, lang string, doc LegalDocument, open *bool) {
	dialog(c, p, open, legalLabel(m, doc), 640, func() {
		LegalBody(c, p, m, lang, doc)
		dialogActions(c, func() {
			components.Button(c, p, components.ButtonOptions{Label: m.Close(), OnClick: func() { *open = false }})
		})
	})
}

func dialog(c *ui.Context, p theme.Tokens, open *bool, title string, maxWidth float32, body func()) {
	width, _ := c.Size()
	ui.DialogBase(c, open, func(backdrop, panel ui.Element) {
		backdrop.Background(p.CardShadow)
		panel.Width(min(maxWidth, width-40)).Padding(20).Label(title).
			Material(theme.GlassSurface(p.SurfaceElevated, 16)).Radius(12).Border(1, p.PopoverStroke).
			Shadow(0, 12, 48, 0, p.CardShadow)
		ui.Column(c).FillWidth().Gap(12).Children(func() {
			ui.Text(c, title).FontSize(17).FontWeight(600).Role(ui.RoleHeading).Level(2)
			body()
		})
	})
}

func dialogActions(c *ui.Context, body func()) {
	ui.Row(c).FillWidth().Gap(8).Justify(ui.End).AlignItems(ui.Center).Children(body)
}
