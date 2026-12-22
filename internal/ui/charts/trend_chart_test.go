package charts

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestTrendChartReadsOnlyRealGroupsInEveryDimension(t *testing.T) {
	for _, by := range []aggregate.GroupBy{aggregate.ByDay, aggregate.ByModel, aggregate.ByProject, aggregate.ByAgent} {
		t.Run(string(by), func(t *testing.T) {
			rows := []model.UsageEvent{
				{Agent: model.ClaudeCode, Model: "合计", Project: "合计", TS: time.Unix(1234567, 0).UTC(), InputTokens: 2, CacheReadTokens: 3},
				{Agent: model.Codex, Model: "other", Project: "project", TS: time.Unix(1234567+86400, 0).UTC(), OutputTokens: 7},
			}
			var state State
			for _, n := range []int{0, 1, 2, 0} {
				a, err := aggregate.Aggregate(rows[:n], by, time.UTC, nil)
				if err != nil {
					t.Fatal(err)
				}
				o := Options{By: by, Groups: a.Groups, Revision: fmt.Sprint(n), Locale: "en"}
				state.read(o, time.Now())
				if len(state.data) != n || state.groupCount != n {
					t.Errorf("for %d real groups, prepared %d categories and counted %d", n, len(state.data), state.groupCount)
				}
				if n == 1 && len(state.data) == 1 && (state.data[0].key != a.Groups[0].Key || state.data[0].total.String() != "5") {
					t.Errorf("category is not the real group: %+v", state.data)
				}
			}
		})
	}
}

func TestTrendChartMeasuresAllVisibleLabelsInEveryCategoryDimension(t *testing.T) {
	for _, by := range []aggregate.GroupBy{aggregate.ByModel, aggregate.ByProject, aggregate.ByAgent} {
		t.Run(string(by), func(t *testing.T) {
			var state State
			o := chartFixture(by, 40)
			long := "model 03 " + strings.Repeat("渠道 and model ", 50)
			o.Groups[3].Label = &long
			tt := ui.NewTester(func(c *ui.Context) { TrendChart(c, &state, o) }, 980, 1200)
			r, ok := tt.Find(o.Label)
			if !ok || r.H != 1040 {
				t.Fatalf("40 categories must occupy a 1040 DIP canvas: %v (found %v)", r, ok)
			}
			var lastY float32
			for i := range 40 {
				text := fmt.Sprintf("model %02d", i)
				if i == 3 {
					for _, label := range tt.Texts() {
						if strings.HasPrefix(label, text) && strings.HasSuffix(label, "…") {
							text = label
							break
						}
					}
					if !strings.HasSuffix(text, "…") {
						t.Fatal("long category must retain its start and use a trailing ellipsis")
					}
				}
				label, ok := tt.Find(text)
				if !ok || label.X < 12 || (i > 0 && label.Y-lastY < 23.9) {
					t.Fatalf("category %d is missing or overlaps: %q %v (found %v)", i, text, label, ok)
				}
				lastY = label.Y
			}
		})
	}
}

func TestTrendChartDayHasFixedHeightAndFourStackedBuckets(t *testing.T) {
	var state State
	o := chartFixture(aggregate.ByDay, 1)
	day := "2026-12-04"
	o.Groups[0].Label = &day
	tt := ui.NewTester(func(c *ui.Context) { TrendChart(c, &state, o) }, 980, 620)
	canvas, ok := tt.Find(o.Label)
	if !ok || canvas.H != 360 || !tt.HasText(day) {
		t.Fatalf("day canvas and axis: %v (found %v), texts %v", canvas, ok, tt.Texts())
	}
	image := tt.Image()
	var x int
	seen := map[ui.Color]bool{}
	for x = int(canvas.X); x < int(canvas.X+canvas.W); x++ {
		seen = map[ui.Color]bool{}
		for y := int(canvas.Y); y < int(canvas.Y+canvas.H); y++ {
			pixel := image.RGBAAt(x, y)
			seen[ui.Color{R: pixel.R, G: pixel.G, B: pixel.B, A: pixel.A}] = true
		}
		p := theme.Palette(false)
		if seen[p.Chart[0]] && seen[p.Chart[1]] && seen[p.Chart[2]] && seen[p.Chart[3]] {
			return
		}
	}
	t.Fatal("none of the vertical columns contains all four colors")
}

func TestTrendChartZoomUsesSliderAndLeavesOrdinaryWheelToThePage(t *testing.T) {
	var state State
	var page ui.ScrollState
	o := chartFixture(aggregate.ByModel, 40)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Scroll(c).TrackScroll(&page).Fill().Children(func() {
			TrendChart(c, &state, o)
			ui.Box(c).Height(500)
		})
	}, 980, 620)

	if start, end := state.Zoom(); start != 0 || end != 100 {
		t.Fatalf("initial zoom: %v–%v", start, end)
	}
	tt.Scroll(500, 200, 0, 150)
	if page.Y <= 0 {
		t.Fatal("ordinary wheel was consumed by the chart")
	}
	pageY := page.Y
	tt.HoldModifiers(ui.Ctrl)
	tt.Scroll(500, 200, 0, -180)
	tt.HoldModifiers(0)
	start, end := state.Zoom()
	if end-start >= 100 || page.Y != pageY {
		t.Fatalf("Ctrl+wheel: zoom %v–%v and page position %v, want zoom and offset %v", start, end, page.Y, pageY)
	}
	count := int(39*end/100+.5) - int(39*start/100+.5) + 1
	if want := float32(max(320, count*24+80)); state.layout.height != want {
		t.Fatalf("zoomed visible category height %v, want %v", state.layout.height, want)
	}
	page.Y = 0
	tt.Frame()
	if err := tt.Click(o.ResetLabel); err != nil {
		t.Fatal(err)
	}
	if start, end := state.Zoom(); start != 0 || end != 100 {
		t.Fatalf("reset zoom: %v–%v", start, end)
	}
	lower, ok := tt.AccessByRole(ui.RoleSlider, o.ZoomLabel+" minimum")
	if !ok {
		t.Fatal("native lower range knob is missing")
	}
	tt.ClickAt(lower.Bounds.X+lower.Bounds.W/2, lower.Bounds.Y+lower.Bounds.H/2)
	tt.Key(0, ui.KeyRight)
	if start, _ := state.Zoom(); start <= 0 {
		t.Fatal("range slider did not update the same zoom state")
	}
}

func TestTrendChartZoomSurvivesRefreshThemeResizeAndHiddenRebuild(t *testing.T) {
	var state State
	show := true
	o := chartFixture(aggregate.ByModel, 40)
	tt := ui.NewTester(func(c *ui.Context) {
		if show {
			TrendChart(c, &state, o)
		}
	}, 1280, 820)
	tt.HoldModifiers(ui.Ctrl)
	tt.Scroll(510, 250, 0, -240)
	tt.HoldModifiers(0)
	start, end := state.Zoom()
	if end-start <= 0 || end-start >= 100 {
		t.Fatal("test requires a zoom selection")
	}
	show = false
	tt.Frame()
	o.Revision, o.Dark = "refresh", true
	o.Groups = append(o.Groups, chartFixture(aggregate.ByModel, 48).Groups[40:]...)
	tt.SetSize(980, 620)
	show = true
	tt.Frame()
	if low, high := state.Zoom(); low != start || high != end {
		t.Fatalf("refreshed chart zoom %v–%v, want %v–%v", low, high, start, end)
	}
	for _, locale := range []string{"zh-Hans", "en"} {
		o.Locale = locale
		tt.SetLocale(locale)
		tt.Frame()
		if low, high := state.Zoom(); low != start || high != end {
			t.Fatalf("localized chart %s zoom %v–%v, want %v–%v", locale, low, high, start, end)
		}
	}
	o.By = aggregate.ByProject
	tt.Frame()
	if start, end := state.Zoom(); start != 0 || end != 100 {
		t.Fatalf("dimension change must reset zoom, got %v–%v", start, end)
	}
}

func TestTrendChartDetailShowsSelectedTotalInEveryDimension(t *testing.T) {
	for _, by := range []aggregate.GroupBy{aggregate.ByDay, aggregate.ByModel, aggregate.ByProject, aggregate.ByAgent} {
		t.Run(string(by), func(t *testing.T) {
			var state State
			o := chartFixture(by, 2)
			o.Locale, o.SeriesLabels = "zh-Hans", [4]string{}
			o.Groups[0].Tokens = model.TokenCounts{Input: 301181762, Output: 28113982, CacheRead: 10493955552}.ToBig()
			tt := ui.NewTester(func(c *ui.Context) { TrendChart(c, &state, o) }, 980, 620)
			label := o.Label + "绘图区"
			plot, ok := tt.AccessByRole(ui.RoleGroup, label)
			if !ok {
				t.Fatal("missing chart plot")
			}
			x, y := plot.Bounds.X, plot.Bounds.Y
			if by == aggregate.ByDay {
				tt.Move(x+plot.Bounds.W/4, y+plot.Bounds.H/2)
			} else {
				tt.Move(x+plot.Bounds.W/2, y+plot.Bounds.H/4)
			}
			plot, _ = tt.AccessByRole(ui.RoleGroup, label)
			want := "model 00\n总 token: 10,823,251,296\n输入: 301,181,762\n输出: 28,113,982\n缓存写: 0\n缓存命中: 10,493,955,552"
			if plot.Value != want || !tt.HasText("总 token") || !tt.HasText("10,823,251,296") {
				t.Fatalf("wrong selected total or breakdown: %q, texts %v", plot.Value, tt.Texts())
			}
		})
	}
}

func TestTrendChartHoverAndKeyboardUseTheFullProjectAndExactBuckets(t *testing.T) {
	var state State
	o := chartFixture(aggregate.ByProject, 2)
	o.Revision = ""
	o.Groups[0].Key = "C:/projects/完整-path-01"
	o.Groups[0].Tokens = model.TokenCounts{Input: 9007199254740993, Output: 4, CacheWrite: 3, CacheRead: 2}.ToBig()
	tt := ui.NewTester(func(c *ui.Context) { TrendChart(c, &state, o) }, 980, 620)
	plot, ok := tt.AccessByRole(ui.RoleGroup, o.Label+" plot")
	if !ok {
		t.Fatal("plot accessible focus target is missing")
	}
	tt.Move(plot.Bounds.X+plot.Bounds.W/2, plot.Bounds.Y+plot.Bounds.H/4)
	if !tt.HasText(o.Groups[0].Key) || !tt.HasText("9,007,199,254,740,993") || !tt.HasText("9,007,199,254,741,002") {
		t.Fatalf("hover detail must include full path and exact tokens, texts %v", tt.Texts())
	}
	tt.Move(975, 610)
	for i := 0; i < 5 && !tt.Focused(o.Label+" plot"); i++ {
		tt.Key(0, ui.KeyTab)
	}
	if !tt.Focused(o.Label + " plot") {
		t.Fatal("Tab did not reach the plot")
	}
	tt.Key(0, ui.KeyHome)
	if !tt.HasText(o.Groups[0].Key) || !tt.HasText("9,007,199,254,740,993") || !tt.HasText("9,007,199,254,741,002") {
		t.Fatal("keyboard selection must open the same detail")
	}
	tt.Frame()
	if !tt.HasText(o.Groups[0].Key) {
		t.Fatal("an unchanged frame must retain keyboard detail without an explicit revision")
	}
	tt.Key(0, ui.KeyDown)
	plot, _ = tt.AccessByRole(ui.RoleGroup, o.Label+" plot")
	if tt.HasText(o.Groups[0].Key) || state.keyboard != 1 || !strings.Contains(plot.Value, "Total tokens: 45\n") {
		t.Fatal("Down must select the next project")
	}
	tt.Key(0, ui.KeyEscape)
	if _, ok := tt.AccessByRole(ui.RoleTooltip, ""); ok {
		t.Fatal("Escape must dismiss the chart detail")
	}
}

func TestTrendChartReplacementAnimatesUnlessReducedMotion(t *testing.T) {
	for _, reduced := range []bool{false, true} {
		t.Run(fmt.Sprint(reduced), func(t *testing.T) {
			var state State
			o := chartFixture(aggregate.ByDay, 2)
			tt := ui.NewTesterWith(func(c *ui.Context) { TrendChart(c, &state, o) }, 980, 620,
				ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: reduced}})
			o.Revision = "filter"
			o.Groups[0].Tokens = model.TokenCounts{Input: 50, CacheWrite: 1000}.ToBig()
			tt.Frame()
			if tt.FramePending() == reduced {
				t.Fatalf("reduced motion %v, animation pending %v", reduced, tt.FramePending())
			}
			tt.Advance(250 * time.Millisecond)
			if tt.FramePending() {
				t.Fatal("filter transition must settle")
			}
		})
	}
}

func TestTrendChartShowsIntermediateBarsOnDimensionChangeAndAfterEmpty(t *testing.T) {
	var state State
	o := chartFixture(aggregate.ByModel, 4)
	tt := ui.NewTester(func(c *ui.Context) { TrendChart(c, &state, o) }, 980, 620)
	countInput := func() int {
		input := theme.Palette(false).Chart[0]
		image := tt.Image()
		count := 0
		for y := range image.Bounds().Dy() {
			for x := range image.Bounds().Dx() {
				pixel := image.RGBAAt(x, y)
				if pixel.R == input.R && pixel.G == input.G && pixel.B == input.B && pixel.A == input.A {
					count++
				}
			}
		}
		return count
	}
	check := func() {
		t.Helper()
		tt.Frame()
		first := countInput()
		tt.Advance(60 * time.Millisecond)
		mid := countInput()
		tt.Advance(70 * time.Millisecond)
		later := countInput()
		tt.Advance(90 * time.Millisecond)
		final := countInput()
		if first >= mid || mid >= later || later >= final {
			t.Fatalf("bar area should grow through intermediate frames: %d → %d → %d → %d", first, mid, later, final)
		}
	}

	o.By = aggregate.ByDay
	check()
	groups := o.Groups
	o.Groups, o.Revision = nil, "empty"
	tt.Frame()
	if _, ok := tt.Find(o.Label); ok || countInput() != 0 {
		t.Fatal("empty data must not retain the chart")
	}
	o.Groups, o.Revision = groups, "recovered"
	check()
}

func chartFixture(by aggregate.GroupBy, count int) Options {
	o := Options{
		By: by, Revision: "initial", Label: "Usage chart", Locale: "en",
		ZoomLabel: "Chart range", ResetLabel: "Show all",
		SeriesLabels: [4]string{"Input", "Output", "Cache write", "Cache hit"},
	}
	for i := range count {
		text := fmt.Sprintf("model %02d", i)
		o.Groups = append(o.Groups, aggregate.Group{
			Key: text, Label: &text, Tokens: model.TokenCounts{
				Input: uint64(20 + count - i), Output: 10, CacheWrite: 8, CacheRead: 6,
			}.ToBig(),
		})
	}
	return o
}
