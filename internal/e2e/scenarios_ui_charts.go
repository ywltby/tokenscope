package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"

	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/ui/charts"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

const uiChartCostExact = "$0.0111789"
const uiChartCostDetail = "$0.0112"

func uiSeedCharts(c *Case) error {
	models := []string{"claude-haiku-4-5-20251001", "claude-sonnet-4-5-20250929", "claude-opus-4-1-20250805"}
	var rules strings.Builder
	for _, model := range models {
		fmt.Fprintf(&rules, "[[model]]\nprefix = %q\ninput = 3\noutput = 15\ncache_write = 3.75\ncache_read = 0.3\n", model)
	}
	if err := os.WriteFile(filepath.Join(c.Data, "pricing.toml"), []byte(rules.String()), 0600); err != nil {
		return err
	}
	now := time.Now().Add(-time.Minute)
	for i := range 6 {
		project := fmt.Sprintf("project-band-%02d", i)
		if err := uiClaudeModelEvent(uiDefaultClaude(c), project, project, models[i%3], 310+i*80, now.AddDate(0, 0, -i)); err != nil {
			return err
		}
	}
	return nil
}

func uiChartRange(nodes []Node) ([2]float64, bool) {
	var values [2]float64
	found := 0
	for _, n := range nodes {
		if n.Role != "slider" {
			continue
		}
		field := slices.Index([]string{"Chart range minimum", "Chart range maximum"}, n.Label)
		if field < 0 {
			continue
		}
		if n.Now == nil || n.Min == nil || n.Max == nil || *n.Min != 0 || *n.Max != 100 ||
			math.IsNaN(*n.Now) || *n.Now < 0 || *n.Now > 100 {
			return values, false
		}
		values[field] = *n.Now
		found |= 1 << field
	}
	return values, found == 3 && values[0] < values[1]
}

func uiModelBands(nodes []Node, plot Rect) ([]Node, error) {
	var models []Node
	for _, n := range nodes {
		if n.Role != "text" || !uiVisible(n) || n.Bounds.X >= plot.X || n.Bounds.X+n.Bounds.Width > plot.X+1 ||
			n.Bounds.Y+n.Bounds.Height/2 < plot.Y || n.Bounds.Y+n.Bounds.Height/2 > plot.Y+plot.Height {
			continue
		}
		s := strings.ToLower(n.Label)
		if strings.Contains(s, "haiku") || strings.Contains(s, "sonnet") || strings.Contains(s, "opus") {
			models = append(models, n)
		}
	}
	if len(models) != 3 {
		return nil, fmt.Errorf("model chart does not expose its three individual axis labels: %v", models)
	}
	slices.SortFunc(models, func(a, b Node) int {
		if a.Bounds.Y < b.Bounds.Y {
			return -1
		}
		if a.Bounds.Y > b.Bounds.Y {
			return 1
		}
		return 0
	})
	center := func(n Node) float64 { return n.Bounds.Y + n.Bounds.Height/2 }
	for i, n := range models {
		if strings.ContainsAny(n.Label, "…") || (i > 0 && center(n)-center(models[i-1]) < 13) {
			return nil, fmt.Errorf("model chart bands overlap or truncate simple model names: %v", models)
		}
	}
	return models, nil
}

func uiColdSegment(s *Session, currentTheme string) error {
	dark := currentTheme == "dark"
	// This is the earliest recorded ready frame, before moving the filter.
	f, err := os.Open(filepath.Join(s.Case.Out, "native-os-dpi.png"))
	if err != nil {
		return err
	}
	img, err := png.Decode(f)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	w, err := uiWindow(s)
	if err != nil {
		return err
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	a, ok := uiNamedRole(nodes, "All apps", "radio")
	if !ok {
		return fmt.Errorf("missing cold-start selected application filter")
	}
	b, ok := uiNamedRole(nodes, "Claude Code", "radio")
	if !ok {
		return fmt.Errorf("missing cold-start unselected application filter")
	}
	content := Rect{Width: w.ContentBounds.Width, Height: w.ContentBounds.Height}
	tokens := theme.Palette(dark)
	accent := color.NRGBA{tokens.Accent.R, tokens.Accent.G, tokens.Accent.B, 255}
	ink := func(n Node) int {
		r := uiPixelRect(n.Bounds, content, img.Bounds())
		// Ignore the icon in the middle and the neighboring segment.
		r = image.Rect(r.Min.X+r.Dx()/4, r.Min.Y, r.Max.X-r.Dx()/4, r.Min.Y+r.Dy()/4)
		return uiCountInk(img, r, []color.NRGBA{accent})
	}
	selected, other := ink(a), ink(b)
	if selected < 4 || selected <= other+3 {
		return fmt.Errorf("cold-start radio highlight lacks a drawn accent: selected px=%d, unselected px=%d", selected, other)
	}
	s.Case.Record("cold_start_accent_pixel_counts", []int{selected, other})
	s.Case.Prove("segmented_cold_start_highlight", "尚未改变筛选时的原生 PNG，应用筛选分段上选中项有实画的强调色边条，旁边未选中项没有；不是仅凭可访问性选中标记。")
	return nil
}

func uiUseCharts(s *Session, currentTheme string) error {
	c := s.Case
	if _, err := uiResize(s, 1280, 820); err != nil {
		return err
	}
	if err := uiCostFocus(s); err != nil {
		return err
	}
	if err := s.Press("By project"); err != nil {
		return err
	}
	if err := s.Action("Usage by project plot", "focus", nil); err != nil {
		return err
	}
	if err := s.Key("Home"); err != nil {
		return err
	}
	// Home selects the largest specific project, never the report footer.
	project, err := uiWaitNode(s, "keyboard-selected project value and exact real buckets", func(n Node) bool {
		return n.Label == "Usage by project plot" && strings.Contains(n.Value, "C:/acceptance/ui-fixture/project-band-05") &&
			strings.Contains(n.Value, "Total tokens: 769\n") &&
			strings.Contains(n.Value, "Input: 710") && strings.Contains(n.Value, "Output: 17") &&
			strings.Contains(n.Value, "Cache write: 19") && strings.Contains(n.Value, "Cache hit: 23")
	})
	if err != nil {
		return err
	}
	if err = s.Capture("keyboard-project-detail.png"); err != nil {
		return err
	}
	if err = s.Key("Down"); err != nil {
		return err
	}
	if _, err = uiWaitNode(s, "next specific project", func(n Node) bool {
		return n.Label == "Usage by project plot" && strings.Contains(n.Value, "C:/acceptance/ui-fixture/project-band-04") &&
			strings.Contains(n.Value, "Total tokens: 689\n")
	}); err != nil {
		return err
	}
	if err = s.Key("Escape"); err != nil {
		return err
	}
	c.Record("project_chart_accessibility_value", project.Value)
	c.Prove("keyboard_triggers_expose_value_and_description", "费用按钮的 DescribedBy 指向四位小数金额与范围说明。项目绘图区按 Home 选中最大项目，显示完整路径、总 token 和四项用量。方向键切换项目时总量同步更新。")

	plot, err := uiChartAnimation(s, currentTheme)
	if err != nil {
		return err
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	bands, err := uiModelBands(nodes, plot.Bounds)
	if err != nil {
		return err
	}
	if err = s.Capture("native-model-readable-rows.png"); err != nil {
		return err
	}
	c.Record("model_axis_bands", bands)
	c.Prove("model_chart_readable_rows", "模型柱状图三条完整短标签各有独立行，坐标覆盖真实绘图区，行中心间距不重叠并与 PNG 取证对应。")

	before, err := uiWaitChartRange(s, nil)
	if err != nil {
		return err
	}
	w, err := uiWindow(s)
	if err != nil {
		return err
	}
	x, y := plot.Bounds.Center()
	y = min(y, w.ContentBounds.Height-35)
	if err = s.Client.Input(c.Ctx, s.Window, InputEvent{Type: "wheel", X: x, Y: y, DY: -130, Mods: []string{"ctrl"}}); err != nil {
		return err
	}
	zoom, err := uiWaitChartRange(s, func(v [2]float64) bool { return v[1]-v[0] < before[1]-before[0] })
	if err != nil {
		return err
	}
	if err = s.Scroll(x, y, 0, 130); err != nil {
		return err
	}
	if _, err = uiWaitChartRange(s, func(v [2]float64) bool { return v == zoom }); err != nil {
		return err
	}
	if err = uiSettingsSection(s, "General"); err != nil {
		return err
	}
	if _, err = uiResize(s, 980, 620); err != nil {
		return err
	}
	otherTheme, label := "dark", "Dark"
	if currentTheme == "dark" {
		otherTheme, label = "light", "Light"
	}
	if err = uiSetFrameTheme(s, label, otherTheme); err != nil {
		return err
	}
	if err = s.Press("Summary"); err != nil {
		return err
	}
	retained, err := uiWaitNode(s, "model plot reflow after hidden resize", func(n Node) bool {
		return n.Label == "Usage by model plot" && n.Bounds.Width < plot.Bounds.Width-120 && n.Bounds.Width > 100
	})
	if err != nil {
		return err
	}
	if _, err = uiWaitChartRange(s, func(v [2]float64) bool { return v == zoom }); err != nil {
		return err
	}
	if err = s.Capture("native-chart-after-hidden-resize.png"); err != nil {
		return err
	}
	if err = s.Press("Show all"); err != nil {
		return err
	}
	if _, err = uiWaitChartRange(s, func(v [2]float64) bool { return v == [2]float64{0, 100} }); err != nil {
		return err
	}
	c.Record("chart_slider_before_and_after_zoom", [][2]float64{before, zoom})
	c.Record("chart_plot_before_and_after_hidden_resize", []Rect{plot.Bounds, retained.Bounds})
	c.Prove("chart_scroll_and_zoom_survive_supported_updates", "Ctrl+轮实际收窄图表双滑块，普通滚轮不改双滑块值；切页期间改变尺寸和原生主题后缩放保持，标题行的显示全部复位至 0–100。")
	c.Prove("summary_chart_survives_hidden_rebuild", "设置页停留时把原生窗口从宽改窄并切换主题，返回汇总后模型绘图区按新宽度重排，仍保留缩放值。")
	return nil
}

func uiCostFocus(s *Session) error {
	c := s.Case
	before, err := uiWaitNode(s, "hero summary cost button", func(n Node) bool {
		return n.Role == "button" && strings.HasPrefix(n.Label, "$") && n.Supports("focus")
	})
	if err != nil {
		return err
	}
	if err = s.Client.Act(c.Ctx, s.Window, before.ID, "focus", nil); err != nil {
		return err
	}
	var amount string
	err = uiEventually(c.Ctx, 6*time.Second, "cost accessibility descriptions point to four-decimal amount and scope", func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		n, ok := uiFind(nodes, func(n Node) bool { return n.ID == before.ID })
		if !ok || !slices.Contains(n.States, "expanded") {
			return false, nil
		}
		var scope bool
		for _, d := range nodes {
			if slices.Contains(n.DescribedBy, d.ID) {
				scope = scope || d.Label == "Current scope"
				if strings.HasPrefix(d.Label, "$") && strings.Contains(d.Label, ".") && len(d.Label) > 5 {
					amount = d.Label
				}
			}
		}
		return scope && amount == uiChartCostDetail, nil
	})
	if err != nil {
		return err
	}
	c.Record("keyboard_hero_cost_and_detail", []string{before.Label, amount})
	if err = s.Capture("keyboard-cost-detail.png"); err != nil {
		return err
	}
	return s.Key("Escape")
}

func uiWaitChartRange(s *Session, filter func([2]float64) bool) ([2]float64, error) {
	var result [2]float64
	err := uiEventually(s.Case.Ctx, 6*time.Second, "read chart's two native slider values", func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		var ok bool
		result, ok = uiChartRange(nodes)
		return ok && (filter == nil || filter(result)), nil
	})
	if err != nil {
		err = fmt.Errorf("%w (observed %v)", err, result)
	}
	return result, err
}

func uiCountInk(img image.Image, r image.Rectangle, colors []color.NRGBA) int {
	count := 0
	r = r.Intersect(img.Bounds())
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			p := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			for _, ink := range colors {
				if uiSameColor(p, ink, 3) {
					count++
					break
				}
			}
		}
	}
	return count
}

type uiModelPaintTrace struct {
	Event, Dimension, Revision        string
	Progress, Before, Painted, Target float64
}

func uiFindChartPaint(raw []byte) (uiModelPaintTrace, bool, error) {
	// A concurrent writer may have appended only part of the last line.
	end := bytes.LastIndexByte(raw, '\n')
	if end < 0 {
		return uiModelPaintTrace{}, false, nil
	}
	for _, line := range bytes.Split(raw[:end], []byte{'\n'}) {
		var e uiModelPaintTrace
		if err := json.Unmarshal(line, &e); err != nil {
			return e, false, fmt.Errorf("read completed chart trace line: %w", err)
		}
		if e.Event != "chart_transition_painted" || e.Dimension != "model" || e.Revision == "" {
			continue
		}
		lo, hi := min(e.Before, e.Target), max(e.Before, e.Target)
		if e.Progress > 0 && e.Progress < 1 && lo >= 0 && hi <= 1e6 &&
			e.Painted > lo+0.05 && e.Painted < hi-0.05 {
			return e, true, nil
		}
	}
	return uiModelPaintTrace{}, false, nil
}

func uiChartAnimation(s *Session, mode string) (Node, error) {
	c := s.Case
	if err := s.Press("By model"); err != nil {
		return Node{}, err
	}
	// Capture software-renders the full scene on MyGo's window thread.
	// Leave that thread free to naturally paint its 200ms animation.
	var witness uiModelPaintTrace
	path := filepath.Join(c.Root, "acceptance-trace.jsonl")
	err := uiEventually(c.Ctx, 7*time.Second, "native FillRadii used intermediate model chart geometry", func() (bool, error) {
		data, err := readFixtureFile(c.Ctx, path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var ok bool
		witness, ok, err = uiFindChartPaint(data)
		return ok, err
	})
	reduced, readErr := uiSystemReducedMotion()
	if err != nil && (readErr != nil || !reduced) {
		return Node{}, err
	}
	if err == nil {
		c.Record("native_chart_transition_sample", witness)
	}
	plot, err := uiWaitNode(s, "ready model plot", func(n Node) bool {
		return n.Label == "Usage by model plot" && n.Bounds.Width > 100
	})
	if err != nil {
		return plot, err
	}
	window, err := uiWindow(s)
	if err != nil {
		return plot, err
	}
	timer := time.NewTimer(220 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-c.Ctx.Done():
		return plot, c.Ctx.Err()
	case <-timer.C:
	}
	end, err := uiCapturePNG(s, "model-transition-final.png")
	if err != nil {
		return plot, err
	}
	palette := theme.Palette(mode == "dark")
	marks := make([]color.NRGBA, 0, len(palette.Chart))
	for _, p := range palette.Chart {
		marks = append(marks, color.NRGBA{p.R, p.G, p.B, 255})
	}
	content := Rect{Width: window.ContentBounds.Width, Height: window.ContentBounds.Height}
	bounds := uiPixelRect(plot.Bounds, content, end.Bounds())
	if full := uiCountInk(end, bounds, marks); full < 50 {
		return plot, fmt.Errorf("settled model chart bar pixels missing from %v", bounds)
	}
	headless, err := uiHeadlessChartWitness()
	if err != nil {
		return plot, err
	}
	c.Record("headless_transition_bar_pixels", headless)
	if witness.Revision != "" {
		c.Prove("ui_chart_transition_preserves_animation", "原生项目图切换到模型图时，一次真实 FillRadii 已提交介于起点与终点的柱长。读取独立验收轨迹后才采集最终 PNG，另用 ui.NewTesterWith 验证三个渲染时刻的像素增长。")
	} else {
		c.Prove("ui_chart_transition_preserves_animation", "实窗检测 Windows 已关闭动画并截获模型最终柱形。独立 ui.NewTesterWith 用正常动画配置实测更新前、中间、最终三帧柱色计数严格递增，未将仿真记作 OS 设置。")
	}
	return plot, nil
}

// Physical Windows can disable animations. A separate native toolkit
// tester gives deterministic paint timing without changing that OS setting.
func uiHeadlessChartWitness() ([3]int, error) {
	var samples [3]int
	var state charts.State
	o := charts.Options{Label: "Transition probe", By: aggregate.ByDay, Locale: "en", Revision: "old",
		Groups: []aggregate.Group{
			{Key: "2026-12-01", Tokens: model.TokenCounts{Input: 10}.ToBig()},
			{Key: "2026-12-02", Tokens: model.TokenCounts{Input: 100}.ToBig()},
		},
	}
	t := ui.NewTesterWith(func(c *ui.Context) { charts.TrendChart(c, &state, o) }, 780, 450,
		ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: false}})
	p, ok := t.AccessByRole(ui.RoleGroup, "Transition probe plot")
	if !ok {
		return samples, fmt.Errorf("headless chart plot did not paint")
	}
	r := image.Rect(int(p.Bounds.X), int(p.Bounds.Y), int(p.Bounds.X+p.Bounds.W), int(p.Bounds.Y+p.Bounds.H))
	ink := theme.Palette(false).Chart[0]
	bar := []color.NRGBA{{ink.R, ink.G, ink.B, 255}}
	samples[0] = uiCountInk(t.Image(), r, bar)
	o.Revision = "new"
	o.Groups[0].Tokens = model.TokenCounts{Input: 75}.ToBig()
	t.Frame()
	t.Advance(70 * time.Millisecond)
	samples[1] = uiCountInk(t.Image(), r, bar)
	t.Advance(180 * time.Millisecond)
	samples[2] = uiCountInk(t.Image(), r, bar)
	if samples[0] <= 0 || samples[1] <= samples[0] || samples[2] <= samples[1] {
		return samples, fmt.Errorf("native chart painter did not produce its distinct intermediate frame")
	}
	return samples, nil
}
