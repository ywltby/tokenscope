package charts

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/chart"
	"github.com/ywltby/tokenscope/internal/app/format"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

// State owns the viewport and chart caches for one mounted or hidden chart.
type State struct {
	start, end           float64
	by                   aggregate.GroupBy
	revision, language   string
	groupCount           int
	data                 []chartGroup
	measure              labelMeasure
	layout               chartLayout
	previous             map[string][4]chart.Span
	transition           bool
	transitionAt         time.Time
	windowWidth          float32
	hover, keyboard      int
	pointerX, pointerY   float32
	pointerOver, focused bool
}

// Zoom returns the current percentages of the full category range.
func (s *State) Zoom() (start, end float64) {
	return s.start, s.end
}

// Options describes a frozen summary page and localized control labels.
type Options struct {
	By     aggregate.GroupBy
	Groups []aggregate.Group
	// Revision identifies a frozen result. A new revision refreshes the
	// chart while retaining zoom if By did not change.
	Revision, Label, Locale, ZoomLabel, ResetLabel string
	SeriesLabels                                   [4]string
	Colors                                         [4]ui.Color
	Dark                                           bool
	GroupLabel                                     func(aggregate.Group) string
}

type chartGroup struct {
	key, label, detail string
	total              bigint.BigUint
	buckets            [4]bigint.BigUint
}

type chartLayout struct {
	first, end    int
	width, height float32
	left          float32
	categories    []string
	amounts       []chart.Tick
	bands         chart.Band
	marks         [][4]chart.Span
}

var chartAnimation = ui.Animation{
	Duration: 200 * time.Millisecond,
	Ease:     ui.CubicBezier(.25, .1, .25, 1),
}

// Trend is a chart prepared for one render pass. Its controls and plot can
// live in separate layout slots while sharing the same viewport.
type Trend struct {
	state *State
	opt   Options
	p     theme.Tokens
}

func PrepareTrend(c *ui.Context, state *State, o Options) Trend {
	if o.By == "" {
		o.By = aggregate.ByDay
	}
	if o.Locale == "" {
		o.Locale = c.Locale()
	}
	chartText(&o)
	state.read(o, c.Now())
	p := theme.Palette(o.Dark)
	for i, color := range o.Colors {
		if color.A == 0 {
			o.Colors[i] = p.Chart[i]
		}
	}
	return Trend{state: state, opt: o, p: p}
}

func (t Trend) Empty() bool { return len(t.state.data) == 0 }

func (t Trend) Controls(c *ui.Context) {
	state, o, p := t.state, t.opt, t.p
	ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
		// The native slider derives both track and handle sizes from Spacing.
		// Scope the compact neutral treatment to this control only.
		compact := *c.Theme()
		compact.Spacing = 3
		compact.Accent, compact.InactiveAccent = p.TextMuted, p.TextMuted
		compact.Border, compact.Focus = p.ControlStroke, p.Accent
		ui.Themed(c, &compact).Background(ui.Transparent).AlignSelf(ui.Center).Children(func() {
			if ui.RangeSlider(c, &state.start, &state.end, 0, 100, 0).
				Label(o.ZoomLabel).Width(150).Disabled(len(state.data) < 2).Changed() {
				state.clearSelection()
			}
		})
		zoomed := state.start != 0 || state.end != 100
		components.Button(c, p, components.ButtonOptions{
			Label: o.ResetLabel, Kind: components.Text, Selected: zoomed, OnClick: func() {
				state.start, state.end = 0, 100
				state.clearSelection()
			},
			Content: func() {
				ink, weight := p.TextSecondary, 400
				if zoomed {
					ink, weight = p.Accent, 600
				}
				ui.Text(c, o.ResetLabel).FontSize(13).FontWeight(weight).TextColor(ink).SingleLine()
			},
		})
	})
}

// Plot draws the four-bucket stacks. Only drawing coordinates, never
// the displayed exact counts, are converted to floating point.
func (t Trend) Plot(c *ui.Context) ui.Element {
	state, o, p := t.state, t.opt, t.p
	root := ui.Column(c).FillWidth().Shrink(0)
	root.Children(func() {
		canvas := ui.Grid(c).Role(ui.RoleGroup).Label(o.Label).Shrink(0)
		windowW, _ := c.Size()
		width := canvas.Bounds().W
		if width <= 0 || state.windowWidth != windowW {
			if width <= 0 {
				width = windowW
			} else {
				width += windowW - state.windowWidth
			}
			state.windowWidth = windowW
			c.AnimationFrame()
		}
		layout := state.reflow(c, width, o)
		canvas.Height(layout.height).Padding(canvasTop, canvasRight, 0, canvasLeft).
			ColumnTracks(ui.Fixed(layout.left), ui.Fr(1)).
			RowTracks(ui.Fr(1), ui.Fixed(canvasBottom))
		day := o.By == aggregate.ByDay
		canvas.Children(func() {
			chart.Plot(c, chart.Axes{}, func(area ui.Element) {
				state.plot(c, area, layout, o, p)
			}).ColumnStart(2).RowStart(1)
			axisLabels(c, layout, day, p.TextSecondary)
		})
	})
	return root
}

// TrendChart renders a self-contained chart outside a card.
func TrendChart(c *ui.Context, state *State, o Options) ui.Element {
	t := PrepareTrend(c, state, o)
	if t.Empty() {
		return ui.Box(c)
	}
	return ui.Column(c).FillWidth().Shrink(0).Children(func() {
		t.Controls(c)
		t.Plot(c)
	})
}

func chartText(o *Options) {
	en := strings.HasPrefix(strings.ToLower(o.Locale), "en")
	switch {
	case o.Label == "" && en:
		o.Label = "Usage chart"
	case o.Label == "":
		o.Label = "用量图表"
	}
	if o.ZoomLabel == "" {
		o.ZoomLabel = "图表范围"
		if en {
			o.ZoomLabel = "Chart range"
		}
	}
	if o.ResetLabel == "" {
		o.ResetLabel = "显示全部"
		if en {
			o.ResetLabel = "Show all"
		}
	}
	defaults := [4]string{"输入", "输出", "缓存写", "缓存命中"}
	if en {
		defaults = [4]string{"Input", "Output", "Cache write", "Cache hit"}
	}
	for i, name := range o.SeriesLabels {
		if name == "" {
			o.SeriesLabels[i] = defaults[i]
		}
	}
}

func (s *State) read(o Options, now time.Time) {
	o.Groups = aggregate.DataGroups(o.Groups)
	newDimension := s.by != o.By
	if !newDimension && s.revision == o.Revision && s.language == o.Locale && s.groupCount == len(o.Groups) &&
		o.Revision != "" {
		return
	}
	data := make([]chartGroup, len(o.Groups))
	for i, group := range o.Groups {
		label := group.Key
		if group.Label != nil {
			label = *group.Label
		}
		if o.GroupLabel != nil {
			label = o.GroupLabel(group)
		}
		detail := label
		if o.By == aggregate.ByProject {
			detail = group.Key
		}
		t := group.Tokens
		data[i] = chartGroup{
			key: group.Key, label: label, detail: detail, total: t.Total(),
			buckets: [4]bigint.BigUint{t.Input, t.Output, t.CacheWrite, t.CacheRead},
		}
	}
	if o.By != aggregate.ByDay {
		slices.SortStableFunc(data, func(a, b chartGroup) int { return b.total.Cmp(a.total) })
	}
	dataChanged := !slices.EqualFunc(s.data, data, sameChartGroup)
	if !newDimension && s.revision == o.Revision && s.language == o.Locale && !dataChanged {
		return
	}
	if newDimension {
		s.start, s.end = 0, 100
	}
	if s.by != "" && (dataChanged || newDimension) && len(data) != 0 {
		progress := s.progress(now)
		snapshot := make(map[string][4]chart.Span, len(s.layout.marks))
		if !newDimension {
			for i, mark := range s.layout.marks {
				key := s.data[s.layout.first+i].key
				for j, span := range mark {
					mark[j] = interpolateSpan(s.previous[key][j], span, progress)
				}
				snapshot[key] = mark
			}
		}
		s.previous = snapshot
		s.transition, s.transitionAt = true, now
	} else if len(data) == 0 {
		s.transition, s.previous = false, nil
	}
	s.clearSelection()
	s.by, s.revision, s.language, s.groupCount = o.By, o.Revision, o.Locale, len(o.Groups)
	s.data = data
	s.layout = chartLayout{}
}

func (s *State) progress(now time.Time) float32 {
	if !s.transition {
		return 1
	}
	fraction := float32(now.Sub(s.transitionAt)) / float32(chartAnimation.Duration)
	return chartAnimation.Ease(max(0, min(1, fraction)))
}

func interpolateSpan(from, to chart.Span, fraction float32) chart.Span {
	return chart.Span{
		Lo: from.Lo + (to.Lo-from.Lo)*fraction,
		Hi: from.Hi + (to.Hi-from.Hi)*fraction,
	}
}

func sameChartGroup(a, b chartGroup) bool {
	if a.key != b.key || a.label != b.label || a.detail != b.detail {
		return false
	}
	for i, value := range a.buckets {
		if value.Cmp(b.buckets[i]) != 0 {
			return false
		}
	}
	return true
}

func (s *State) clearSelection() {
	s.hover, s.keyboard = -1, -1
	s.pointerOver = false
}

func (s *State) reflow(c *ui.Context, width float32, o Options) chartLayout {
	measureChanged := s.measure.use(c)
	first, end := categoryRange(len(s.data), s.start, s.end)
	current := s.layout
	if !measureChanged && current.first == first && current.end == end && current.width == width && current.height != 0 {
		return current
	}
	l := chartLayout{first: first, end: end, width: width}
	groups := s.data[first:end]
	l.categories = make([]string, len(groups))
	if o.By == aggregate.ByDay {
		l.height = 360
		for i, group := range groups {
			l.categories[i] = group.label
		}
	} else {
		l.height = categoryHeight(len(groups))
		budget := labelBudget(width)
		var widest float32
		for i, group := range groups {
			text, measured := s.measure.endEllipsis(c, group.label, budget)
			l.categories[i] = text
			widest = max(widest, measured)
		}
		l.left = axisWidth(widest)
	}
	l.bands = chart.NewBand(l.categories...).Padding(.3, .15)
	l.amounts, l.marks = stackGroups(groups, o.Locale)
	if o.By == aggregate.ByDay {
		var widest float32
		for _, tick := range l.amounts {
			widest = max(widest, s.measure.width(c, tick.Label))
		}
		l.left = axisWidth(widest)
	}
	s.layout = l
	return l
}

// categoryRange returns a half-open range of actual, discrete categories.
func categoryRange(n int, start, end float64) (int, int) {
	if n == 0 {
		return 0, 0
	}
	last := float64(n - 1)
	return int(math.Round(last * start / 100)), int(math.Round(last*end/100)) + 1
}

func stackGroups(groups []chartGroup, locale string) ([]chart.Tick, [][4]chart.Span) {
	var total bigint.BigUint
	for _, group := range groups {
		if group.total.Cmp(total) > 0 {
			total = group.total
		}
	}
	power := max(0, total.DecimalDigits()-290)
	scaleValue := func(value bigint.BigUint) float64 {
		text := value.String()
		if power != 0 {
			text += "e-" + strconv.Itoa(power)
		}
		n, _ := strconv.ParseFloat(text, 64)
		return n
	}
	series := make([][]float64, 4)
	for bucket := range series {
		series[bucket] = make([]float64, len(groups))
		for i, group := range groups {
			series[bucket][i] = scaleValue(group.buckets[bucket])
		}
	}
	stacked := chart.Stack(series, chart.StackStandard)
	scale := chart.NewLinear(0, max(1, scaleValue(total))).Nice(5)
	scale.Clamp = true
	scale.Format = func(value float64) string { return format.CompactTokenAxis(value, power, locale) }
	marks := make([][4]chart.Span, len(groups))
	for i := range groups {
		for bucket := range stacked {
			seg := stacked[bucket][i]
			marks[i][bucket] = scale.Span(seg.Lo, seg.Hi)
		}
	}
	return scale.Ticks(5), marks
}

func axisLabels(c *ui.Context, l chartLayout, day bool, ink ui.Color) {
	label := func(text string) { ui.Text(c, text).NoWrap().FontSize(axisFontSize).TextColor(ink) }
	left := ui.Column(c).ColumnStart(1).RowStart(1).MarginRight(labelGap)
	left.Children(func() {
		place := func(fromTop float32, text string) {
			ui.Row(c).Absolute().Left(0).Right(0).TopPercent(fromTop * 100).Height(0).
				Justify(ui.End).AlignItems(ui.Center).Children(func() { label(text) })
		}
		if day {
			for _, tick := range l.amounts {
				place(1-tick.At, tick.Label)
			}
			return
		}
		for i, text := range l.categories {
			place(l.bands.At(i), text)
		}
	})
	bottom := ui.Column(c).ColumnStart(2).RowStart(2)
	bottom.Children(func() {
		place := func(fromLeft float32, text string) {
			ui.Column(c).Absolute().LeftPercent(fromLeft * 100).Top(8).Width(0).
				AlignItems(ui.Center).Children(func() { label(text) })
		}
		if day {
			space := max(1, int((l.width-canvasLeft-canvasRight-l.left)/80))
			step := max(1, (len(l.categories)+space-1)/space)
			for i := 0; i < len(l.categories); i += step {
				place(l.bands.At(i), l.categories[i])
			}
			return
		}
		for _, tick := range l.amounts {
			place(tick.At, tick.Label)
		}
	})
}

func (s *State) plot(c *ui.Context, area ui.Element, l chartLayout, o Options, p theme.Tokens) {
	day := o.By == aggregate.ByDay
	plotLabel := o.Label + "绘图区"
	if strings.HasPrefix(strings.ToLower(o.Locale), "en") {
		plotLabel = o.Label + " plot"
	}
	area.Role(ui.RoleGroup).Label(plotLabel).Focusable().FocusRingColor(p.Accent)
	n := len(l.marks)
	r := area.Bounds()
	extent := r.H
	if day {
		extent = r.W
	}
	area.HandleInput(func(ev ui.InputEvent) bool {
		if ev.Kind != ui.InputScroll || ev.Mods&ui.Ctrl == 0 || ev.DY == 0 || n == 0 {
			return false
		}
		out := ev.Y
		if day {
			out = ev.X
		}
		s.wheelZoom(ev.DY, out/max(1, extent))
		return true
	})
	selected := s.selectGroup(area, l, day)
	progress := s.progress(c.Now())
	if c.Preferences().ReduceMotion {
		progress = 1
	}
	if progress < 1 {
		c.AnimationFrame()
	} else {
		s.transition, s.previous = false, nil
	}
	area.Draw(func(painter *ui.Painter, box ui.Rect) {
		for _, tick := range l.amounts {
			if day {
				y := chart.Y(box, tick.At)
				painter.Line(box.X, y, box.X+box.W, y, 1, p.Separator)
			} else {
				x := chart.X(box, tick.At)
				painter.Line(x, box.Y, x, box.Y+box.H, 1, p.Separator)
			}
		}
		observe := observeChartPaint(o.By, o.Revision, progress)
		for i, mark := range l.marks {
			from := s.previous[s.data[l.first+i].key]
			band := l.bands.Band(i)
			drawStack(painter, box, day, band, mark, from, progress, o.Colors, observe)
		}
	})
	if selected >= 0 {
		item := s.data[l.first+selected]
		showChartDetail(c, area, l.bands.At(selected), item, o, p)
	}
}

func (s *State) wheelZoom(delta, anchorFraction float32) {
	if len(s.data) < 2 {
		return
	}
	fraction := float64(max(0, min(1, anchorFraction)))
	span := s.end - s.start
	minSpan := 100 / float64(len(s.data)-1)
	target := max(minSpan, min(100, span*math.Exp(float64(delta)/360)))
	start := s.start - fraction*(target-span)
	s.start = max(0, min(100-target, start))
	s.end = s.start + target
	s.clearSelection()
}

func (s *State) selectGroup(area ui.Element, l chartLayout, day bool) int {
	n := len(l.categories)
	if n == 0 {
		return -1
	}
	if s.hover >= n || s.keyboard >= n {
		s.clearSelection()
	}
	focused := area.Focused()
	if !focused {
		s.keyboard = -1
	}
	x, y, over := area.PointerPosition()
	if over && (!s.pointerOver || s.pointerX != x || s.pointerY != y) {
		r := area.Bounds()
		pointer := y / max(1, r.H)
		if day {
			pointer = x / max(1, r.W)
		}
		s.hover = -1
		if index, ok := l.bands.Index(pointer); ok {
			s.hover = index
		}
		s.keyboard = -1
	} else if !over {
		s.hover = -1
	}
	s.pointerX, s.pointerY, s.pointerOver = x, y, over
	switch {
	case area.Shortcut(0, ui.KeyEscape):
		s.hover, s.keyboard = -1, -1
	case area.Shortcut(0, ui.KeyHome):
		s.keyboard = 0
	case area.Shortcut(0, ui.KeyEnd):
		s.keyboard = n - 1
	case area.Shortcut(0, ui.KeyLeft) || area.Shortcut(0, ui.KeyUp):
		s.keyboard = max(0, s.keyboard-1)
	case area.Shortcut(0, ui.KeyRight) || area.Shortcut(0, ui.KeyDown):
		s.keyboard = min(n-1, s.keyboard+1)
	case focused && !s.focused && s.hover < 0:
		s.keyboard = 0
	}
	s.focused = focused
	if s.keyboard >= 0 {
		return s.keyboard
	}
	return s.hover
}

type chartPaintObserver func(before, painted, target float32)

func drawStack(p *ui.Painter, box ui.Rect, day bool, band chart.Span, mark, from [4]chart.Span, progress float32, palette [4]ui.Color, observe chartPaintObserver) {
	var last int
	for i, span := range mark {
		if span.Hi > span.Lo {
			last = i
		}
	}
	for i, span := range mark {
		span = interpolateSpan(from[i], span, progress)
		a, b := span.Lo, span.Hi
		if b <= a {
			continue
		}
		var r ui.Rect
		var radii [4]float32
		if day {
			width := min(36, (band.Hi-band.Lo)*box.W)
			top := chart.Y(box, b)
			r = ui.Rect{X: chart.X(box, band.Mid()) - width/2, Y: top, W: width, H: chart.Y(box, a) - top}
			if i == last {
				radii = [4]float32{4, 4, 0, 0}
			}
		} else {
			height := min(16, (band.Hi-band.Lo)*box.H)
			left := chart.X(box, a)
			r = ui.Rect{X: left, Y: chart.Y(box, 1-band.Mid()) - height/2, W: chart.X(box, b) - left, H: height}
			if i == last {
				radii = [4]float32{0, 4, 4, 0}
			}
		}
		p.FillRadii(r, radii, palette[i])
		if observe != nil {
			extent, painted := box.W, r.W
			if day {
				extent, painted = box.H, r.H
			}
			observe((from[i].Hi-from[i].Lo)*extent, painted, (mark[i].Hi-mark[i].Lo)*extent)
		}
	}
}

func showChartDetail(c *ui.Context, area ui.Element, pos float32, item chartGroup, o Options, p theme.Tokens) {
	x, y := float32(.55), 1-pos
	if o.By == aggregate.ByDay {
		x, y = pos, .7
	}
	anchor := chart.Point(c, x, y, 1, 1).IgnoreInput(true)
	type detailRow struct{ label, value string }
	rows := [1 + len(item.buckets)]detailRow{
		{locales.In(o.Locale).TotalTokens(), format.GroupDecimalInteger(item.total.String())},
	}
	for i, n := range item.buckets {
		rows[i+1] = detailRow{o.SeriesLabels[i], format.GroupDecimalInteger(n.String())}
	}
	values := make([]string, 1, len(rows)+1)
	values[0] = item.detail
	for _, row := range rows {
		values = append(values, row.label+": "+row.value)
	}
	area.Value(strings.Join(values, "\n"))
	ui.Overlay(c, func() {
		width, _ := c.Size()
		ui.Column(c).Role(ui.RoleTooltip).IgnoreInput(true).
			AttachTo(anchor, ui.AnchorBottom, ui.AnchorTop).AttachEdgeMargin(12).
			MarginTop(8).Padding(12).Gap(6).MaxWidth(min(480, width-24)).Radius(12).
			Material(theme.GlassSurface(p.SurfaceElevated, 16)).Border(1, p.PopoverStroke).TextColor(p.Text).
			Children(func() {
				ui.Text(c, item.detail).FontWeight(600)
				for i, row := range rows {
					ui.Row(c).Gap(14).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
						label := ui.Text(c, row.label)
						value := ui.Text(c, row.value).FontFeatures("tnum")
						if i == 0 {
							label.FontWeight(600)
							value.FontWeight(600)
						} else {
							label.TextColor(p.TextSecondary)
						}
					})
				}
			})
	})
}
