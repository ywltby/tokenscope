package components

import (
	"fmt"
	"image/color"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestSegmentedColdStartAndKeyboard(t *testing.T) {
	for _, dark := range []bool{false, true} {
		t.Run(fmt.Sprintf("dark=%v", dark), func(t *testing.T) {
			p := theme.Palette(dark)
			selected := 1
			changes := 0
			tt := ui.NewTesterWith(func(c *ui.Context) {
				theme.Apply(c, dark)
				ui.Column(c).Fill().Padding(16).Gap(12).Children(func() {
					Segmented(c, p, SegmentedOptions{
						Label: "分组方式", Selected: &selected, OnChange: func(int) { changes++ },
						Items: []Segment{{Label: "按日"}, {Label: "按模型"}, {Label: "仅图标", Icon: func(c *ui.Context, tint ui.Color) {
							ui.Box(c).Size(16, 16).Background(tint).AccessHidden(true)
						}}},
					})
					ui.Button(c, "下一控件")
				})
			}, 480, 180, ui.TesterOptions{Dark: dark, Preferences: ui.Preferences{ReduceMotion: true}})
			group, ok := tt.AccessByRole(ui.RoleRadioGroup, "分组方式")
			if !ok || group.Bounds.H < 38 {
				t.Fatalf("segment track must leave room for the 32px hit area and frame: %+v", group)
			}
			model, ok := tt.AccessByRole(ui.RoleRadio, "按模型")
			if !ok || !model.Checked || model.Bounds.W <= 0 {
				t.Fatalf("首帧未选中模型分段，实际为 %+v", model)
			}
			if !segmentAccentOnTop(tt, p.Accent, model.Bounds) || tt.FramePending() {
				t.Fatal("首帧应绘制完整强调色描边且不请求后续帧")
			}
			icon, ok := tt.AccessByRole(ui.RoleRadio, "仅图标")
			if !ok || icon.Bounds.W != 32 || icon.Bounds.H != 32 || icon.Description != "仅图标" {
				t.Fatalf("图标分段应使用 32px 命中区并提供名称和说明，实际为 %+v", icon)
			}
			first, _ := tt.AccessByRole(ui.RoleRadio, "按日")
			inset := first.Bounds.X - group.Bounds.X
			if inset < 3 || inset != icon.Bounds.Y-group.Bounds.Y ||
				inset != group.Bounds.X+group.Bounds.W-icon.Bounds.X-icon.Bounds.W ||
				inset != group.Bounds.Y+group.Bounds.H-icon.Bounds.Y-icon.Bounds.H {
				t.Fatalf("asymmetric segment track %v around %v through %v", group.Bounds, first.Bounds, icon.Bounds)
			}
			pixel := tt.Image().RGBAAt(int(icon.Bounds.X+icon.Bounds.W/2), int(icon.Bounds.Y+icon.Bounds.H/2))
			if channelDistance(pixel, p.TextSecondary) > 2 {
				t.Fatalf("图标应在分段中央绘制，实际中心色为 %v", pixel)
			}

			tt.Key(0, ui.KeyTab)
			if !tt.Focused("按模型") {
				t.Fatal("Tab 应进入组内当前选中项")
			}
			tt.Key(0, ui.KeyRight)
			if selected != 2 || changes != 1 || !tt.Focused("仅图标") {
				t.Fatalf("右键切换异常，选中 %d，回调 %d 次", selected, changes)
			}
			tt.Key(0, ui.KeyLeft)
			if selected != 1 || changes != 2 {
				t.Fatalf("左键切换异常，选中 %d，回调 %d 次", selected, changes)
			}
			tt.Key(0, ui.KeyTab)
			if !tt.Focused("下一控件") {
				t.Fatal("Tab 应离开整组")
			}
		})
	}
}

func TestSegmentedMovesOnlyAfterSelection(t *testing.T) {
	p := theme.Palette(false)
	selected := 0
	items := []Segment{{Label: "One"}, {Label: "Two"}}
	tt := ui.NewTester(func(c *ui.Context) {
		theme.Apply(c, false)
		ui.Column(c).Fill().Padding(16).Children(func() {
			Segmented(c, p, SegmentedOptions{Label: "Group", Selected: &selected, Items: items})
		})
	}, 480, 180)
	two, _ := tt.AccessByRole(ui.RoleRadio, "Two")
	if err := tt.Click("Two"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(60 * time.Millisecond)
	if segmentAccentOnTop(tt, p.Accent, two.Bounds) {
		t.Fatal("普通动态效果下选中块应平移至目标")
	}
	tt.Advance(160 * time.Millisecond)
	if !segmentAccentOnTop(tt, p.Accent, two.Bounds) {
		t.Fatal("选中块未在 200ms 后抵达目标")
	}

	items[0].Label = "An expanded first label"
	tt.Frame()
	resized, _ := tt.AccessByRole(ui.RoleRadio, "Two")
	if resized.Bounds.X <= two.Bounds.X || !segmentAccentOnTop(tt, p.Accent, resized.Bounds) || tt.FramePending() {
		t.Fatal("文字宽度变化后选中块应当在本帧重新对齐")
	}
}

func segmentAccentOnTop(tt *ui.Tester, tint ui.Color, r ui.Rect) bool {
	image := tt.Image()
	exact := color.RGBA{R: tint.R, G: tint.G, B: tint.B, A: 255}
	for offset := 0; offset < 2; offset++ {
		hits := 0
		for x := int(r.X); x < int(r.X+r.W); x++ {
			if image.RGBAAt(x, int(r.Y)+offset) == exact {
				hits++
			}
		}
		if hits > int(r.W)/2 {
			return true
		}
	}
	return false
}

func TestNoticeBarKeepsMergedActions(t *testing.T) {
	for _, inline := range []bool{false, true} {
		t.Run(fmt.Sprintf("inline=%v", inline), func(t *testing.T) {
			p := theme.Palette(false)
			var calls []string
			tt := ui.NewTester(func(c *ui.Context) {
				theme.Apply(c, false)
				ui.Column(c).Fill().Padding(16).Children(func() {
					NoticeBar(c, p, NoticeOptions{
						Inline: inline,
						Labels: NoticeLabels{Expand: "详情", Collapse: "收起", Count: func(n int) string {
							return fmt.Sprintf("（共 %d 条通知）", n)
						}},
						Items: []Notice{
							{Text: "数据源异常", Severity: NoticeWarning, Actions: []NoticeAction{{Label: "去设置", Run: func() { calls = append(calls, "settings") }}}},
							{Text: "刷新失败", Severity: NoticeError, Actions: []NoticeAction{{Label: "重试", Run: func() { calls = append(calls, "retry") }}}},
						},
					})
				})
			}, 480, 240)
			headline := "刷新失败（共 2 条通知）"
			alert, ok := tt.AccessByRole(ui.RoleAlert, headline)
			if !ok || !tt.HasText(headline) || tt.HasText("数据源异常") {
				t.Fatal("折叠时应只显示最高严重级别与通知总数")
			}
			pixel := tt.Image().RGBAAt(int(alert.Bounds.X+alert.Bounds.W-8), int(alert.Bounds.Y+alert.Bounds.H/2))
			fill := p.Surface
			if inline {
				fill = p.Fill
			}
			want := fill.Over(p.Canvas)
			if channelDistance(pixel, want) > 12 {
				t.Fatalf("通知条底色为 %v，期望接近 %v", pixel, want)
			}
			if err := tt.Click("重试"); err != nil {
				t.Fatal(err)
			}
			if err := tt.Click("详情"); err != nil {
				t.Fatal(err)
			}
			if !tt.HasText("数据源异常") || !tt.HasText("刷新失败") {
				t.Fatal("展开后应逐条显示通知")
			}
			if err := tt.Click("去设置"); err != nil {
				t.Fatal(err)
			}
			if len(calls) != 2 || calls[0] != "retry" || calls[1] != "settings" {
				t.Fatalf("通知动作调用不正确，实际为 %v", calls)
			}
			if err := tt.Click("收起"); err != nil {
				t.Fatal(err)
			}
			if tt.HasText("数据源异常") {
				t.Fatal("收起后应隐藏详情")
			}
		})
	}
}

func channelDistance(a color.RGBA, b ui.Color) int {
	diff := func(a, b uint8) int {
		return max(int(a)-int(b), int(b)-int(a))
	}
	return diff(a.R, b.R) + diff(a.G, b.G) + diff(a.B, b.B)
}
