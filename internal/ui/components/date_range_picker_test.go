package components

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestDateRangePickerShortcutsCommitExactlyOneGroup(t *testing.T) {
	o := DateRangePickerOptions{}
	tt, changes := newDateRangeTest(&o, 980, 620, false)
	for _, item := range []struct {
		before, shortcut, after string
		want                    timeutil.QueryRangeOptions
	}{
		{"全部时间", "当日", "当日", timeutil.QueryRangeOptions{Days: pointer(uint32(1))}},
		{"当日", "24h", "过去 24 小时", timeutil.QueryRangeOptions{RollingHours: pointer(uint32(24))}},
		{"过去 24 小时", "7d", "近 7 天", timeutil.QueryRangeOptions{Days: pointer(uint32(7))}},
		{"近 7 天", "14d", "近 14 天", timeutil.QueryRangeOptions{Days: pointer(uint32(14))}},
		{"近 14 天", "30d", "近 30 天", timeutil.QueryRangeOptions{Days: pointer(uint32(30))}},
		{"近 30 天", "全部时间", "全部时间", timeutil.QueryRangeOptions{}},
	} {
		t.Run(item.shortcut, func(t *testing.T) {
			openDateRange(t, tt, item.before)
			if !tt.Focused("当日") {
				t.Fatal("展开时焦点应落到首个快捷项")
			}
			count := *changes
			dateTabTo(t, tt, item.shortcut)
			tt.Key(0, ui.KeyEnter)
			if *changes != count+1 || !reflect.DeepEqual(o.Range, item.want) {
				t.Fatalf("快捷项应立即提交独立查询参数，实际 %+v，变更 %d 次", o.Range, *changes-count)
			}
			if _, ok := tt.AccessByRole(ui.RolePopup, "日期范围"); ok {
				t.Fatal("快捷项生效后浮层仍然打开")
			}
			if !tt.Focused(item.after) {
				t.Fatal("关闭后焦点应回到日期触发器")
			}
		})
	}
}

func TestDateRangePickerWholeDaysKeepCustomParameters(t *testing.T) {
	o := DateRangePickerOptions{Range: timeutil.QueryRangeOptions{Days: pointer(uint32(7))},
		Resolved: &query.RangeView{Granularity: "day", From: pointer("2026-10-01"), To: pointer("2026-10-07")}}
	tt, changes := newDateRangeTest(&o, 980, 620, false)
	name := "近 7 天：10/1 – 10/7"
	openDateRange(t, tt, name)
	assertDateField(t, tt, "开始日期", "2026-10-01", false)
	assertDateField(t, tt, "结束日期", "2026-10-07", false)
	if item, ok := tt.AccessByRole(ui.RoleToggleButton, "7d"); !ok || !item.Checked {
		t.Fatalf("快捷项必须公开当前选中状态，实际 %+v", item)
	}
	if err := tt.Click("Outside"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tt.AccessByRole(ui.RolePopup, "日期范围"); ok || *changes != 0 {
		t.Fatal("点外应关闭并丢弃草稿")
	}
	openDateRange(t, tt, name)
	dateTabTo(t, tt, "确定")
	tt.Key(0, ui.KeyEnter)
	want := timeutil.QueryRangeOptions{StartAt: pointer("2026-10-01T00:00"), EndAt: pointer("2026-10-07T23:59")}
	if *changes != 1 || !reflect.DeepEqual(o.Range, want) {
		t.Fatalf("自定义整日仍提交时刻参数，实际 %+v", o.Range)
	}
	converted, err := timeutil.ResolveQueryRange(o.Range, tt.Now(), o.Location)
	if err != nil || converted.Kind() != timeutil.RangeDay {
		t.Fatalf("整日自定义由后端归为自然日，实际 %s，错误 %v", converted.Kind(), err)
	}
}

func TestDateRangePickerKeyboardMatrix(t *testing.T) {
	for _, size := range [][2]int{{980, 620}, {1280, 820}} {
		for _, dark := range []bool{false, true} {
			for _, locale := range []string{"zh-Hans", "en"} {
				t.Run(fmt.Sprintf("%dx%d/%t/%s", size[0], size[1], dark, locale), func(t *testing.T) {
					o := DateRangePickerOptions{Locale: locale}
					tt, changes := newDateRangeTest(&o, size[0], size[1], dark)
					names := dateTestNames(locale)
					openDateRange(t, tt, names.all)
					panel, ok := tt.AccessByRole(ui.RolePopup, names.panel)
					if !ok || panel.Bounds.X < 0 || panel.Bounds.Y < 0 || panel.Bounds.X+panel.Bounds.W > float32(size[0]) ||
						panel.Bounds.Y+panel.Bounds.H > float32(size[1]) {
						t.Fatalf("应显示一层可见操作浮层，实际 %+v", panel.Bounds)
					}
					for _, node := range tt.AccessAll() {
						if node.Role == ui.RolePopup && node.Name != names.panel {
							t.Fatalf("禁止次级浮层，实际 %q", node.Name)
						}
					}
					palette := theme.Palette(dark)
					pixel := tt.Image().RGBAAt(int(panel.Bounds.X+panel.Bounds.W/2), int(panel.Bounds.Y+4))
					if channelDistance(pixel, palette.PopoverSolid) > 2 {
						t.Fatalf("操作面板应使用实色衬底，实际 %v", pixel)
					}
					assertDateField(t, tt, names.startTime, "00:00", false)
					assertDateField(t, tt, names.endTime, "23:59", false)
					typeDateField(t, tt, names.startDate, "2026-01-02")
					typeDateField(t, tt, names.startTime, "08:15")
					typeDateField(t, tt, names.endDate, "2026-01-03")
					typeDateField(t, tt, names.endTime, "09:45")
					if *changes != 0 {
						t.Fatal("Tab 只能提交字段草稿")
					}
					dateTabTo(t, tt, names.confirm)
					tt.Key(0, ui.KeyEnter)
					want := timeutil.QueryRangeOptions{StartAt: pointer("2026-01-02T08:15"), EndAt: pointer("2026-01-03T09:45")}
					if *changes != 1 || !reflect.DeepEqual(o.Range, want) {
						t.Fatalf("键盘提交区间实际 %+v，变更 %d 次", o.Range, *changes)
					}
				})
			}
		}
	}
}

func TestDateRangePickerRejectsInvalidDraftAndDiscardsIt(t *testing.T) {
	for _, tc := range []struct{ name, field, value, invalid string }{
		{"日期格式", "开始日期", "2026-2-03", "日期"},
		{"非法公历日", "开始日期", "2026-02-30", "日期"},
		{"时刻格式", "开始时刻", "9:15", "时刻"},
		{"越界时刻", "结束时刻", "25:00", "时刻"},
		{"起止倒挂", "开始日期", "2026-01-04", "晚于"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := DateRangePickerOptions{Range: timeutil.QueryRangeOptions{
				StartAt: pointer("2026-01-02T00:00"), EndAt: pointer("2026-01-03T23:59"),
			}}
			before := o.Range
			tt, changes := newDateRangeTest(&o, 980, 620, false)
			openDateRange(t, tt, "自定义范围")
			typeDateField(t, tt, tc.field, tc.value)
			dateTabTo(t, tt, "确定")
			tt.Key(0, ui.KeyEnter)
			alert, ok := tt.AccessByRole(ui.RoleAlert, "")
			if !ok || !strings.Contains(alert.Name, tc.invalid) || *changes != 0 || !reflect.DeepEqual(o.Range, before) {
				t.Fatalf("应提示并拒绝错误，当前提示 %q、参数 %+v、变更 %d 次", alert.Name, o.Range, *changes)
			}
			tt.Key(0, ui.KeyEscape)
			openDateRange(t, tt, "自定义范围")
			assertDateField(t, tt, "开始日期", "2026-01-02", false)
			assertDateField(t, tt, "结束时刻", "23:59", false)
			typeDateField(t, tt, "开始日期", "2026-01-01")
			dateTabTo(t, tt, "取消")
			tt.Key(0, ui.KeySpace)
			if *changes != 0 || !reflect.DeepEqual(o.Range, before) {
				t.Fatal("取消和 Escape 不应改动已提交查询")
			}
			openDateRange(t, tt, "自定义范围")
			assertDateField(t, tt, "开始日期", "2026-01-02", false)
		})
	}
}

func TestDateRangePickerUntilNowIgnoresDisabledEnd(t *testing.T) {
	o := DateRangePickerOptions{Range: timeutil.QueryRangeOptions{
		StartAt: pointer("2026-01-02T08:15"), EndAt: pointer("2026-01-03T09:45"),
	}}
	tt, changes := newDateRangeTest(&o, 980, 620, false)
	openDateRange(t, tt, "自定义范围")
	typeDateField(t, tt, "结束日期", "2026-02-30")
	typeDateField(t, tt, "结束时刻", "25:00")
	dateTabTo(t, tt, "结束于现在")
	tt.Key(0, ui.KeySpace)
	assertDateField(t, tt, "结束日期", "2026-02-30", true)
	assertDateField(t, tt, "结束时刻", "25:00", true)
	if node, ok := tt.AccessByRole(ui.RoleTable, "结束日期日历"); !ok || !node.Disabled {
		t.Fatal("结束日历也应禁用")
	}
	dateTabTo(t, tt, "确定")
	tt.Key(0, ui.KeyEnter)
	want := timeutil.QueryRangeOptions{StartAt: pointer("2026-01-02T08:15"), UntilNow: true}
	if *changes != 1 || !reflect.DeepEqual(o.Range, want) {
		t.Fatalf("只应发送 start_at 与 until_now，实际 %+v", o.Range)
	}
}

func TestDateRangePickerCenterAnchorKeepsErrorAndActionsVisible(t *testing.T) {
	for _, zoom := range []float32{1, 1.5} {
		t.Run(fmt.Sprint(zoom), func(t *testing.T) {
			o := DateRangePickerOptions{Location: time.UTC}
			tt := ui.NewTester(func(c *ui.Context) {
				theme.Apply(c, false)
				ui.Box(c).Fill().Children(func() {
					ui.Box(c).Absolute().Left(410).TopPercent(48).Children(func() {
						DateRangePicker(c, theme.Palette(false), o)
					})
				})
			}, 980, 620)
			tt.SetZoom(zoom)
			openDateRange(t, tt, "全部时间")
			typeDateField(t, tt, "结束时刻", "25:00")
			dateTabTo(t, tt, "确定")
			tt.Key(0, ui.KeyEnter)
			popover, ok := tt.AccessByRole(ui.RolePopup, "日期范围")
			if !ok {
				t.Fatal("无效草稿应保留浮层")
			}
			errorNote, ok := tt.AccessByRole(ui.RoleAlert, "")
			if !ok || errorNote.Bounds.H == 0 {
				t.Fatal("校验错误必须在面板内可见")
			}
			for _, label := range []string{"取消", "确定"} {
				button, ok := tt.AccessByRole(ui.RoleButton, label)
				if !ok || button.Bounds.H < 32*zoom || button.Bounds.Y+button.Bounds.H > 620 {
					t.Fatalf("操作 %q 未完全显示，实际 %+v", label, button.Bounds)
				}
			}
			if err := tt.Click("取消"); err != nil {
				t.Fatal(err)
			}
			if _, ok := tt.AccessByRole(ui.RolePopup, popover.Name); ok {
				t.Fatal("点击取消后浮层仍可见")
			}
		})
	}
}

func TestDateRangePickerCalendarSynchronizesBothWays(t *testing.T) {
	o := DateRangePickerOptions{Locale: "en", Range: timeutil.QueryRangeOptions{
		StartAt: pointer("2026-01-02T08:15"), EndAt: pointer("2026-01-03T09:45"),
	}}
	tt, changes := newDateRangeTest(&o, 980, 620, false)
	openDateRange(t, tt, "Custom range")
	typeDateField(t, tt, "Start date", "2026-03-17")
	typeDateField(t, tt, "End date", "2026-04-22")
	for _, day := range []string{"March 17, 2026", "April 22, 2026"} {
		if cell, ok := tt.AccessByRole(ui.RoleButton, day); !ok || !cell.Checked {
			t.Fatalf("内联日历没有选中键入的日期 %q", day)
		}
	}
	dateTabTo(t, tt, "Start date calendar")
	tt.Key(0, ui.KeyRight)
	assertDateField(t, tt, "Start date", "2026-03-17", false)
	tt.Key(0, ui.KeyEnter)
	assertDateField(t, tt, "Start date", "2026-03-18", false)
	assertDateField(t, tt, "Start time", "08:15", false)
	if err := tt.Click("April 25, 2026"); err != nil {
		t.Fatal(err)
	}
	assertDateField(t, tt, "End date", "2026-04-25", false)
	assertDateField(t, tt, "End time", "09:45", false)
	if *changes != 0 {
		t.Fatal("日历只能改动草稿")
	}
}

func TestDateRangePickerRestoresLegacyBoundsAndUsesResolvedLabel(t *testing.T) {
	o := DateRangePickerOptions{
		Range:    timeutil.QueryRangeOptions{From: pointer("20251231"), To: pointer("2026-01-02")},
		Resolved: &query.RangeView{Granularity: "day", From: pointer("2025-12-31"), To: pointer("2026-01-02")},
	}
	tt, changes := newDateRangeTest(&o, 1280, 820, true)
	if !tt.HasText("2025/12/31–2026/1/2") {
		t.Fatal("应显示后端冻结的跨年日期范围")
	}
	openDateRange(t, tt, "自定义范围：2025/12/31 – 2026/1/2")
	assertDateField(t, tt, "开始日期", "2025-12-31", false)
	assertDateField(t, tt, "结束日期", "2026-01-02", false)
	assertDateField(t, tt, "开始时刻", "00:00", false)
	assertDateField(t, tt, "结束时刻", "23:59", false)
	tt.Key(0, ui.KeyEscape)
	if *changes != 0 || o.Range.From == nil || o.Range.To == nil {
		t.Fatal("回填与关闭不应替换旧查询参数")
	}
}

type dateNames struct {
	all, panel, startDate, startTime, endDate, endTime, confirm string
}

func dateTestNames(locale string) dateNames {
	if locale == "en" {
		return dateNames{"All time", "Date range", "Start date", "Start time", "End date", "End time", "Apply"}
	}
	return dateNames{"全部时间", "日期范围", "开始日期", "开始时刻", "结束日期", "结束时刻", "确定"}
}

func newDateRangeTest(o *DateRangePickerOptions, width, height int, dark bool) (*ui.Tester, *int) {
	changes := 0
	o.Location = time.FixedZone("UTC+08", 8*60*60)
	o.OnChange = func(r timeutil.QueryRangeOptions) {
		changes++
		o.Range = r
		o.Resolved = nil
	}
	tt := ui.NewTesterWith(func(c *ui.Context) {
		theme.Apply(c, dark)
		ui.Column(c).Fill().Padding(24).AlignItems(ui.Start).Children(func() {
			ui.Box(c).Height(90)
			DateRangePicker(c.Key("date"), theme.Palette(dark), *o)
		})
		ui.Box(c).Absolute().Right(24).Top(24).Children(func() { ui.Button(c, "Outside") })
	}, width, height, ui.TesterOptions{
		Dark: dark, Preferences: ui.Preferences{ReduceMotion: true},
		Now: time.Date(2026, time.October, 7, 14, 0, 0, 0, time.UTC),
	})
	if o.Locale == "en" {
		tt.SetLocale("en-US")
	} else {
		tt.SetLocale("zh-Hans")
	}
	return tt, &changes
}

func dateTabTo(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	for range 40 {
		if tt.Focused(name) {
			return
		}
		tt.Key(0, ui.KeyTab)
	}
	t.Fatalf("Tab 未到达 %q，当前节点 %+v", name, tt.AccessAll())
}

func openDateRange(t *testing.T, tt *ui.Tester, trigger string) {
	t.Helper()
	dateTabTo(t, tt, trigger)
	tt.Key(0, ui.KeyEnter)
	name := "日期范围"
	if trigger == "All time" || trigger == "Custom range" {
		name = "Date range"
	}
	if _, ok := tt.AccessByRole(ui.RolePopup, name); !ok {
		t.Fatalf("未打开 %q 日期浮层", trigger)
	}
}

func typeDateField(t *testing.T, tt *ui.Tester, name, value string) {
	t.Helper()
	dateTabTo(t, tt, name)
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Type(value)
	tt.Key(0, ui.KeyTab)
	assertDateField(t, tt, name, value, false)
}

func assertDateField(t *testing.T, tt *ui.Tester, name, value string, disabled bool) {
	t.Helper()
	field, ok := tt.AccessByRole(ui.RoleTextField, name)
	if !ok || field.Value != value || field.Disabled != disabled {
		t.Fatalf("字段 %q 实际为 %q，禁用 %t，存在 %t", name, field.Value, field.Disabled, ok)
	}
}

func pointer[T any](value T) *T { return &value }
