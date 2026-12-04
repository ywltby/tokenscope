package views

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestAboutVersionAndOfflineLegalEntry(t *testing.T) {
	for _, spec := range []struct {
		w, h                                       int
		dark                                       bool
		tag, settings, about, policy, terms, close string
	}{
		{980, 620, true, "en", "Settings", "About", "Privacy Policy", "License Agreement", "Close"},
		{1280, 820, false, "zh-Hans", "设置", "关于", "隐私政策", "用户许可协议", "关闭"},
	} {
		tt := ui.NewTesterWith(readyRoot(t, &Business{}).Render, spec.w, spec.h, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}, Dark: spec.dark})
		tt.SetLocale(spec.tag)
		click(t, tt, spec.settings)
		click(t, tt, spec.about)
		present(t, tt, "v-fixture.7")
		click(t, tt, spec.policy)
		if spec.tag == "en" {
			present(t, tt, "The Simplified Chinese legal text is authoritative.")
		}
		click(t, tt, spec.close)
		click(t, tt, spec.terms)
		click(t, tt, spec.close)
		present(t, tt, "v-fixture.7")
	}
}
