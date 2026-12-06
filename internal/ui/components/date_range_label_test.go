package components

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestDateRangePickerUsesFrozenRangeForVisibleAndAccessibleText(t *testing.T) {
	start, end := "2026-10-12T08:00", "2026-10-12T17:00"
	resolved := query.RangeView{Granularity: "instant", StartLocal: "2026-10-12T09:00", EndLocal: "2026-10-12T18:00"}
	p := theme.Palette(false)
	tt := ui.NewTesterWith(func(c *ui.Context) {
		DateRangePicker(c, p, DateRangePickerOptions{
			Range:    timeutil.QueryRangeOptions{StartAt: &start, EndAt: &end},
			Resolved: &resolved,
			Location: time.UTC,
			Locale:   "zh-Hans",
		})
	}, 980, 620, ui.TesterOptions{Now: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)})
	if !tt.HasText("10/12 09:00–18:00") {
		t.Fatalf("触发器未显示后端冻结的区间：%v", tt.Texts())
	}
	for _, node := range tt.AccessAll() {
		if node.Role == ui.RoleButton && strings.Contains(node.Name, "10/12 09:00") &&
			strings.Contains(node.Name, "10/12 18:00") && node.Bounds.W <= 220 {
			return
		}
	}
	t.Fatal("日期触发器缺少完整可访问范围，或超过 220px")
}
