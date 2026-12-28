package dialogs

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func TestLegalBodyFormatsBundledDocumentsOffline(t *testing.T) {
	for _, tc := range []struct {
		doc                             LegalDocument
		title, section, marker, content string
	}{
		{Policy, "TokenScope 隐私政策", "一、适用范围", "•", "https://github.com/ywltby/tokenscope/issues"},
		{Terms, "TokenScope 最终用户许可与免责协议", "一、软件授权与 MIT 许可证的关系", "1.", "【特别重要提示】"},
	} {
		t.Run(tc.title, func(t *testing.T) {
			tt := ui.NewTester(func(c *ui.Context) {
				LegalBody(c, theme.Palette(false), locales.In("zh-Hans"), "zh-Hans", tc.doc)
			}, 600, 420)
			text := strings.Join(tt.Texts(), "\n")
			for _, want := range []string{"\n生效日期：", "\n适用范围：", tc.content, "\n" + tc.marker + "\n"} {
				if !strings.Contains(text, want) {
					t.Errorf("missing formatted text %q", want)
				}
			}
			for _, raw := range []string{"\\\n", "**", "`", "]("} {
				if strings.Contains(text, raw) {
					t.Errorf("visible Markdown delimiter %q", raw)
				}
			}
			for _, label := range []string{tc.title, tc.section} {
				if _, ok := tt.AccessByRole(ui.RoleHeading, label); !ok {
					t.Errorf("missing heading %q", label)
				}
			}
			for _, node := range tt.AccessAll() {
				if node.Role == ui.RoleLink {
					t.Errorf("unexpected actionable link %q in offline text", node.Name)
				}
			}
		})
	}
}

func TestInstallerConsentRequiresExplicitChoice(t *testing.T) {
	for _, lang := range []string{"zh-Hans", "en"} {
		t.Run(lang, func(t *testing.T) {
			m := locales.In(lang)
			doc, accepted, declined := 0, 0, 0
			tt := ui.NewTester(func(c *ui.Context) {
				InstallerConsent(c, theme.Palette(false), m, lang, &doc, func() { accepted++ }, func() { declined++ })
			}, 730, 620)
			text := strings.Join(tt.Texts(), "\n")
			if !strings.Contains(text, m.InstallerNotice("13")) || lang == "en" && !strings.Contains(text, m.LegalAuthority()) {
				t.Fatal("missing notice or language information")
			}
			tt.Key(0, ui.KeyEnter)
			tt.Key(0, ui.KeyTab)
			tt.Key(0, ui.KeyRight)
			if doc != int(Terms) || accepted != 0 || declined != 0 {
				t.Fatalf("keyboard navigation: doc=%d accepted=%d declined=%d", doc, accepted, declined)
			}
			tt.Key(0, ui.KeyEscape)
			if accepted != 0 || declined != 1 {
				t.Fatal("escape must cancel")
			}
			if err := tt.Click(m.InstallerDecline()); err != nil || declined != 2 || accepted != 0 {
				t.Fatal("decline", err)
			}
			if err := tt.Click(m.InstallerAccept()); err != nil || accepted != 1 {
				t.Fatal("accept", err)
			}
		})
	}
}
