package locales

import "testing"

func TestCatalogExplicitLanguageAndSourceFallback(t *testing.T) {
	for _, v := range []struct{ tag, summary, policy string }{
		{"zh-Hans", "汇总", "隐私政策"},
		{"en", "Summary", "Privacy Policy"},
		{"en-GB", "Summary", "Privacy Policy"},
		{"fr", "汇总", "隐私政策"},
	} {
		m := In(v.tag)
		if m.Summary() != v.summary || m.PrivacyPolicy() != v.policy {
			t.Errorf("%s: summary=%q policy=%q", v.tag, m.Summary(), m.PrivacyPolicy())
		}
	}
}
