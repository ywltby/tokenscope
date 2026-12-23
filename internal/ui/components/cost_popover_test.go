package components

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/format"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestCostPopoverUsesOneAnchoredPanelForHoverFocusAndClick(t *testing.T) {
	par := CostPopoverOptions{
		Scope: CostRange, Amount: "36904.05543584144",
		Parts: []CostPart{
			{Label: "请求明细估算", Amount: "24760.05182734384"},
			{Label: "日汇总费用（全部已记录）", Amount: "12144.0036084976"},
		},
		Formulas: []CostFormula{
			{Label: "输入（扣除缓存）", Tokens: "12000", UnitPrice: "0.150000001", Subtotal: "0.001800000012"},
		},
	}
	drills := 0
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Padding(24).Gap(20).AlignItems(ui.Start).Children(func() {
			ui.Row(c).Gap(16).OnClick(func() { drills++ }).Children(func() {
				CostPopover(c.Key("range"), theme.Palette(false), par)
				ui.Text(c, "下钻")
			})
		})
		ui.Box(c).Absolute().Left(700).Top(450).Children(func() { ui.Button(c, "外部") })
	}, 980, 620)

	const trigger = "$36,904.06"
	const title = "当前范围费用"
	expectCostPopover(t, tt, trigger, title, false)

	moveCostPointer(t, tt, trigger)
	expectCostPopover(t, tt, trigger, title, true)
	for _, value := range []string{"$36,904.0554", "$24,760.0518", "$12,144.0036", "输入（扣除缓存） · 12,000 × $0.150000001 / M ≈ $0.0018"} {
		if !slices.Contains(tt.Texts(), value) {
			t.Errorf("费用浮层缺少 %q，当前文本 %q", value, tt.Texts())
		}
	}
	if !tt.HasText("USD / 1M token") {
		t.Error("费用浮层未标明单价量纲")
	}
	if got, _ := tt.AccessByRole(ui.RoleButton, trigger); !strings.Contains(got.Description, "$36,904.0554") || strings.Contains(got.Description, par.Amount) {
		t.Errorf("费用按钮描述应与浮层显示一致，实际描述 %q", got.Description)
	}
	moveCostPointer(t, tt, title)
	expectCostPopover(t, tt, trigger, title, true)
	tt.Move(700, 450)
	expectCostPopover(t, tt, trigger, title, false)

	tt.Key(0, ui.KeyTab)
	if !tt.Focused(trigger) {
		t.Fatalf("Tab 未到达费用触发器，当前无障碍节点 %+v", tt.AccessAll())
	}
	expectCostPopover(t, tt, trigger, title, true)
	tt.Key(0, ui.KeyEscape)
	expectCostPopover(t, tt, trigger, title, false)
	if !tt.Focused(trigger) {
		t.Fatal("Escape 移除了费用触发器的焦点")
	}
	tt.Key(0, ui.KeyEnter)
	expectCostPopover(t, tt, trigger, title, true)
	tt.Key(0, ui.KeySpace)
	expectCostPopover(t, tt, trigger, title, false)

	if err := tt.Click(trigger); err != nil {
		t.Fatal(err)
	}
	tt.Move(700, 450)
	expectCostPopover(t, tt, trigger, title, true)
	if err := tt.Click("外部"); err != nil {
		t.Fatal(err)
	}
	expectCostPopover(t, tt, trigger, title, false)
	if drills != 0 {
		t.Fatalf("费用触发器误触发行下钻 %d 次", drills)
	}
	if err := tt.Click("下钻"); err != nil {
		t.Fatal(err)
	}
	if drills != 1 {
		t.Fatalf("直接点击表格行后预期下钻 1 次，实际 %d 次", drills)
	}
}

func TestCostPopoverKeepsEveryEdgeVisible(t *testing.T) {
	const width, height = 980, 620
	for _, corner := range []struct {
		name        string
		right, down bool
	}{
		{name: "左上"},
		{name: "右上", right: true},
		{name: "左下", down: true},
		{name: "右下", right: true, down: true},
	} {
		t.Run(corner.name, func(t *testing.T) {
			tt := ui.NewTesterWith(func(c *ui.Context) {
				container := ui.Box(c).Absolute()
				if corner.right {
					container.Right(1)
				} else {
					container.Left(1)
				}
				if corner.down {
					container.Bottom(1)
				} else {
					container.Top(1)
				}
				container.Children(func() {
					CostPopover(c, theme.Palette(true), CostPopoverOptions{
						Scope: CostRow, Locale: "en", Amount: "1.005", Partial: true,
						Details: []string{"The source reports the exact amount in its own currency records."},
					})
				})
			}, width, height, ui.TesterOptions{Dark: true, Preferences: ui.Preferences{ReduceMotion: true}})
			const trigger, title = "$1.01", "Row cost"
			moveCostPointer(t, tt, trigger)
			expectCostPopover(t, tt, trigger, title, true)
			panel, _ := tt.AccessByRole(ui.RolePopup, title)
			anchor, _ := tt.AccessByRole(ui.RoleButton, trigger)
			r := panel.Bounds
			if r.X < 0 || r.Y < 0 || r.W <= 0 || r.H <= 0 || r.X+r.W > width || r.Y+r.H > height {
				t.Fatalf("窗口 %d×%d 内浮层越界，实际 %+v", width, height, r)
			}
			if r.W != 480 || !tt.HasText("$1.0050") {
				t.Fatalf("费用浮层宽度或精度不符，实际 %+v，文本 %q", r, tt.Texts())
			}
			if corner.down && r.Y+r.H > anchor.Bounds.Y || !corner.down && r.Y < anchor.Bounds.Y+anchor.Bounds.H {
				t.Fatalf("浮层应在锚点外自动翻转，面板 %+v，锚点 %+v", r, anchor.Bounds)
			}
			// Follow the shared edge one DIP at a time, like a pointer traveling to the panel.
			x := anchor.Bounds.X + anchor.Bounds.W/2
			if corner.down {
				for y := anchor.Bounds.Y + 2; y > r.Y+r.H-3; y-- {
					tt.Move(x, y)
					expectCostPopover(t, tt, trigger, title, true)
				}
			} else {
				for y := anchor.Bounds.Y + anchor.Bounds.H - 2; y < r.Y+3; y++ {
					tt.Move(x, y)
					expectCostPopover(t, tt, trigger, title, true)
				}
			}
		})
	}
}

func TestCostPopoverWrapsLongAmountsAndFormulas(t *testing.T) {
	digits := strings.Repeat("1234567890", 24) + "1"
	amount := "1." + digits
	unitPrice := "0." + digits
	longPart := strings.Repeat("1234567890", 10)
	formula := "Input · 12,000 × $" + unitPrice + " / M ≈ $1.1235"
	tt := ui.NewTester(func(c *ui.Context) {
		CostPopover(c, theme.Palette(false), CostPopoverOptions{
			Scope: CostRange, Locale: "en", Amount: amount,
			Parts: []CostPart{{Label: "Recorded daily cost", Amount: longPart + ".12345"}},
			Formulas: []CostFormula{
				{Label: "Input", Tokens: "12000", UnitPrice: unitPrice, Subtotal: amount},
			},
		})
	}, 980, 620)
	const trigger, title = "$1.12", "Current scope"
	moveCostPointer(t, tt, trigger)
	expectCostPopover(t, tt, trigger, title, true)
	panel, _ := tt.AccessByRole(ui.RolePopup, title)
	for _, text := range []string{"$" + format.GroupDecimalInteger(longPart) + ".1235", formula} {
		r, ok := tt.Find(text)
		if !ok || r.H <= 20 || r.X < panel.Bounds.X || r.X+r.W > panel.Bounds.X+panel.Bounds.W {
			access, _ := tt.AccessByRole(ui.RoleText, text)
			t.Fatalf("长费用文本应原样换行，实际 %+v，无障碍边界 %+v，面板 %+v，文本存在 %v", r, access.Bounds, panel.Bounds, ok)
		}
	}
}

func TestCostPopoverScrollsWithKeyboardAndHidesTheThumbAfterIdle(t *testing.T) {
	const title, trigger = "Row cost", "$10.25"
	var page ui.ScrollState
	details := make([]string, 70)
	for i := range details {
		details[i] = fmt.Sprintf("Evidence %02d", i)
	}
	tt := ui.NewTesterWith(func(c *ui.Context) {
		ui.Scroll(c).TrackScroll(&page).Padding(20).Children(func() {
			ui.Column(c).Height(1600).AlignItems(ui.Start).Children(func() {
				CostPopover(c, theme.Palette(false), CostPopoverOptions{
					Locale: "en", Amount: "10.25", Details: details,
				})
			})
		})
	}, 980, 620, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
	tt.Key(0, ui.KeyTab)
	expectCostPopover(t, tt, trigger, title, true)
	tt.Key(0, ui.KeyTab)
	focus, ok := tt.AccessByRole(ui.RoleScroll, title)
	if !ok || !focus.Focused {
		t.Fatalf("Tab 未聚焦费用浮层滚动区，节点存在 %v，焦点状态 %v", ok, focus.Focused)
	}
	first, ok := tt.Find(details[0])
	if !ok || first.H <= 0 {
		t.Fatal("初始滚动位置没有显示第一条费用依据")
	}
	tt.Key(0, ui.KeyPageDown)
	if page.Y != 0 {
		t.Fatalf("费用浮层键盘滚动移动了外层页面，滚动位置 %v", page.Y)
	}
	if first, ok = tt.Find(details[0]); ok && first.H > 0 {
		t.Fatalf("PageDown 后首条证据仍可见，边界 %+v", first)
	}
	var later string
	for _, label := range details[20:] {
		if r, ok := tt.Find(label); ok && r.H > 0 {
			later = label
			break
		}
	}
	if later == "" {
		t.Fatal("PageDown 没有显示后续费用依据")
	}
	panel, _ := tt.AccessByRole(ui.RolePopup, title)
	scrollEdge := func() []byte {
		img := tt.Image()
		x := int(panel.Bounds.X + panel.Bounds.W - 11)
		var edge []byte
		for y := int(panel.Bounds.Y + 12); y < int(panel.Bounds.Y+panel.Bounds.H-12); y++ {
			offset := img.PixOffset(x, y)
			edge = append(edge, img.Pix[offset:offset+9*4]...)
		}
		return edge
	}
	shown := scrollEdge()
	tt.Advance(799 * time.Millisecond)
	if !bytes.Equal(shown, scrollEdge()) {
		t.Fatal("滚动未停止满 800 ms，滑块提前隐藏")
	}
	position, _ := tt.Find(later)
	tt.Advance(time.Millisecond)
	if bytes.Equal(shown, scrollEdge()) {
		t.Fatal("停止滚动 800 ms 后滑块仍然可见")
	}
	if after, ok := tt.Find(later); !ok || after != position {
		t.Fatalf("滑块隐藏改变了费用正文布局，之前 %+v，之后 %+v", position, after)
	}
	tt.Key(0, ui.KeyEscape)
	expectCostPopover(t, tt, trigger, title, false)
	if !tt.Focused(trigger) {
		t.Fatal("从滚动区按 Escape 后焦点未回到费用触发器")
	}
}

func moveCostPointer(t *testing.T, tt *ui.Tester, text string) {
	t.Helper()
	r, ok := tt.Find(text)
	if !ok || r.W <= 0 || r.H <= 0 {
		t.Fatalf("找不到可见的 %q，当前文本 %q", text, tt.Texts())
	}
	tt.Move(r.X+r.W/2, r.Y+r.H/2)
}

func expectCostPopover(t *testing.T, tt *ui.Tester, trigger, title string, open bool) {
	t.Helper()
	button, ok := tt.AccessByRole(ui.RoleButton, trigger)
	if !ok || !button.Focusable {
		t.Fatalf("缺少可聚焦的费用按钮 %q", trigger)
	}
	popups := 0
	for _, node := range tt.AccessAll() {
		if node.Role == ui.RolePopup {
			popups++
		}
	}
	if open {
		if popups != 1 || !tt.HasText(title) || !slices.Contains(button.DescribedBy, title) || !strings.Contains(button.Description, title) {
			t.Fatalf("预期单浮层 %q 与其无障碍描述，浮层数 %d，按钮 %+v，文本 %q", title, popups, button, tt.Texts())
		}
	} else if popups != 0 || tt.HasText(title) || len(button.DescribedBy) != 0 {
		t.Fatalf("浮层关闭后仍有内容，浮层数 %d，按钮 %+v，文本 %q", popups, button, tt.Texts())
	}
}
