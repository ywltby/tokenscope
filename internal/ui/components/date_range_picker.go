package components

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

type DateRangePickerOptions struct {
	Range timeutil.QueryRangeOptions
	State *DatePickerState
	// Resolved describes the frozen result of the committed Range.
	Resolved *query.RangeView
	Location *time.Location
	Locale   string
	OnChange func(timeutil.QueryRangeOptions)
}

const (
	dateFieldLayout   = "2006-01-02"
	clockFieldLayout  = "15:04"
	dateScrollbarIdle = 800 * time.Millisecond
)

type dateRangeText struct {
	panel, all, today, rolling, custom, since string
	date, clock, start, end, calendar         string
	untilNow, cancel, confirm                 string
	badDate, badClock, backwards, invalid     string
	lastDays, nameSpan, nameSince             string
}

func dateRangeLabels(locale string) dateRangeText {
	if locale == "en" || strings.HasPrefix(locale, "en-") {
		return dateRangeText{
			panel: "Date range", all: "All time", today: "Today", rolling: "Past 24 hours", custom: "Custom range", since: "Since %s",
			start: "Start", end: "End", date: "%s date", clock: "%s time", calendar: "%s calendar",
			untilNow: "End at present", cancel: "Cancel", confirm: "Apply",
			badDate: "Enter a valid date in yyyy-MM-dd format.", badClock: "Enter a valid time in 24-hour HH:mm format.",
			backwards: "The start must not be later than the end.", invalid: "The range is invalid in the reporting time zone.",
			lastDays: "Last %d days", nameSpan: "%s: %s – %s", nameSince: "%s: since %s",
		}
	}
	return dateRangeText{
		panel: "日期范围", all: "全部时间", today: "当日", rolling: "过去 24 小时", custom: "自定义范围", since: "%s 起",
		start: "开始", end: "结束", date: "%s日期", clock: "%s时刻", calendar: "%s日历",
		untilNow: "结束于现在", cancel: "取消", confirm: "确定",
		badDate: "请输入有效公历日期，格式为 yyyy-MM-dd。", badClock: "请输入有效的 24 小时时刻，格式为 HH:mm。",
		backwards: "起始日期或时刻不能晚于结束。", invalid: "此范围在统计时区内无效。",
		lastDays: "近 %d 天", nameSpan: "%s：%s – %s", nameSince: "%s：%s 起",
	}
}

type dateEndpoint struct {
	date, clock string
	calendar    time.Time
}

type dateDraft struct {
	start, end dateEndpoint
	until      bool
	err        string
}

// DatePickerState retains the open editor and draft across page unmounts.
type DatePickerState struct {
	open       bool
	draft      dateDraft
	scroll     ui.ScrollState
	lastY      float32
	lastScroll time.Time
}

// DateRangePicker renders one native operation popover. Editing and
// calendar navigation update a draft. Only a shortcut or Apply commits it.
func DateRangePicker(c *ui.Context, p theme.Tokens, o DateRangePickerOptions) ui.Element {
	loc := o.Location
	if loc == nil {
		loc = time.UTC
	}
	now := c.Now()
	today := now.In(loc)
	words := dateRangeLabels(o.Locale)
	label, name, selected := dateTriggerLabels(o.Range, o.Resolved, today.Year(), words)
	trigger := Button(c, p, ButtonOptions{
		Label: name, Description: name, Selected: selected,
		Content: func() {
			if selected {
				ui.Text(c, label).FontSize(13).FontWeight(600).SingleLine()
				return
			}
			ui.Box(c).Size(18, 18).AccessHidden(true).Draw(func(painter *ui.Painter, r ui.Rect) {
				painter.Stroke(ui.Rect{X: r.X + 2, Y: r.Y + 4, W: 14, H: 12}, p.Text, 2, 1.5)
				painter.Line(r.X+2, r.Y+8, r.X+16, r.Y+8, 1.5, p.Text)
				painter.Line(r.X+6, r.Y+2, r.X+6, r.Y+6, 1.5, p.Text)
				painter.Line(r.X+12, r.Y+2, r.X+12, r.Y+6, 1.5, p.Text)
			})
		},
	}).MaxWidth(220)
	s := o.State
	if s == nil {
		s = ui.Local(trigger, "date-range", func() DatePickerState { return DatePickerState{} })
	}
	if trigger.Clicked() {
		s.open = !s.open
		if s.open {
			s.draft = newDateDraft(o.Range, o.Resolved, today)
			s.scroll = ui.ScrollState{}
			s.lastY = 0
			s.lastScroll = time.Time{}
		}
	}
	if !s.open {
		// A tooltip would compete with the attached operation surface for
		// the same anchor, so attach it only while the picker is closed.
		return trigger.Tooltip(name)
	}
	closePicker := func() {
		s.open = false
		trigger.Focus()
		c.Invalidate()
	}
	commit := func(value timeutil.QueryRangeOptions) {
		closePicker()
		if o.OnChange != nil {
			o.OnChange(value)
		}
	}

	width, height := c.Size()
	anchor := trigger.Bounds()
	room := max(anchor.Y, height-anchor.Y-anchor.H) - 16
	if s.scroll.Y != s.lastY {
		s.lastY = s.scroll.Y
		s.lastScroll = now
	}
	idle := now.Sub(s.lastScroll)
	if idle < dateScrollbarIdle {
		c.After(dateScrollbarIdle - idle)
	}
	var closedByKey bool
	panel := ui.PopoverBase(c, trigger, &s.open, func(panel ui.Element) {
		panel.Label(words.panel).Width(min(width-16, 536)).AttachEdgeMargin(8).
			Radius(12).Border(1, p.PopoverStroke).Background(p.PopoverSolid).Shadow(0, 12, 48, 0, p.CardShadow)
		if panel.OverlayShortcut(0, ui.KeyEscape) {
			closedByKey = true
		}
		ui.Column(c).Padding(12).Gap(8).Children(func() {
			draft := &s.draft
			footerHeight := float32(74)
			if draft.err != "" {
				footerHeight += 36
			}
			ui.Scroll(c).FillWidth().MaxHeight(max(32, room-footerHeight)).PaddingRight(12).
				TrackScroll(&s.scroll).KeepScrollbars(true).Scrollbars(idle < dateScrollbarIdle).
				Children(func() {
					ui.Column(c).FillWidth().Padding(4, 0).Gap(8).Children(func() {
						dateShortcuts(c, p, o.Range, words, commit)
						ui.Row(c).FillWidth().Gap(12).Children(func() {
							dateFields(c.Key("start"), p, &draft.start, words.start, words, false, &draft.err)
							dateFields(c.Key("end"), p, &draft.end, words.end, words, draft.until, &draft.err)
						})
						until := ui.Checkbox(c, &draft.until, words.untilNow)
						if until.Changed() {
							draft.err = ""
						}
						ui.Row(c).FillWidth().Gap(12).Children(func() {
							dateCalendar(c.Key("start-calendar"), &draft.start, fmt.Sprintf(words.calendar, fmt.Sprintf(words.date, words.start)), false, &draft.err)
							dateCalendar(c.Key("end-calendar"), &draft.end, fmt.Sprintf(words.calendar, fmt.Sprintf(words.date, words.end)), draft.until, &draft.err)
						})
					})
				})
			if draft.err != "" {
				ui.Text(c, draft.err).Role(ui.RoleAlert).FontSize(12).TextColor(p.Error)
			}
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				Button(c, p, ButtonOptions{Label: words.cancel, OnClick: closePicker})
				Button(c, p, ButtonOptions{Label: words.confirm, Kind: Primary, OnClick: func() {
					value, problem := draft.query(now, loc, words)
					if problem != "" {
						draft.err = problem
						c.Invalidate()
						return
					}
					commit(value)
				}})
			})
		})
	})
	if closedByKey {
		closePicker()
	}
	if !s.open {
		c.Invalidate()
		return trigger
	}
	return trigger.Expanded(true).Controls(panel)
}

func dateShortcuts(c *ui.Context, p theme.Tokens, committed timeutil.QueryRangeOptions, words dateRangeText, commit func(timeutil.QueryRangeOptions)) {
	type shortcut struct {
		label string
		value timeutil.QueryRangeOptions
	}
	items := []shortcut{
		{label: words.today, value: timeutil.QueryRangeOptions{Days: dateValue(uint32(1))}},
		{label: "24h", value: timeutil.QueryRangeOptions{RollingHours: dateValue(uint32(24))}},
		{label: "7d", value: timeutil.QueryRangeOptions{Days: dateValue(uint32(7))}},
		{label: "14d", value: timeutil.QueryRangeOptions{Days: dateValue(uint32(14))}},
		{label: "30d", value: timeutil.QueryRangeOptions{Days: dateValue(uint32(30))}},
		{label: words.all},
	}
	ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
		for i, item := range items {
			active := committed == (timeutil.QueryRangeOptions{}) && item.value == (timeutil.QueryRangeOptions{}) ||
				committed.Days != nil && item.value.Days != nil && *committed.Days == *item.value.Days ||
				committed.RollingHours != nil && item.value.RollingHours != nil && *committed.RollingHours == *item.value.RollingHours
			button := Button(c, p, ButtonOptions{Label: item.label, Selected: active, OnClick: func() { commit(item.value) }}).
				Role(ui.RoleToggleButton).Checked(active)
			if i == 0 {
				button.AutoFocus()
			}
		}
	})
}

func dateFields(c *ui.Context, p theme.Tokens, endpoint *dateEndpoint, label string, words dateRangeText, disabled bool, message *string) {
	ui.Column(c).Width(0).Grow(1).Gap(4).Children(func() {
		ui.Text(c, label).FontSize(12).TextColor(p.TextSecondary)
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			date := ui.TextInput(c.Key("date"), &endpoint.date).Width(0).Grow(1).Height(32).FontFeatures("tnum").
				Label(fmt.Sprintf(words.date, label)).Placeholder("yyyy-MM-dd").
				Disabled(disabled).Value(endpoint.date).FocusRingColor(p.Accent).FocusRingOffset(2)
			clock := ui.TextInput(c.Key("time"), &endpoint.clock).Width(68).Height(32).FontFeatures("tnum").
				Label(fmt.Sprintf(words.clock, label)).Placeholder("HH:mm").
				Disabled(disabled).Value(endpoint.clock).FocusRingColor(p.Accent).FocusRingOffset(2)
			if disabled {
				return
			}
			if date.Changed() || clock.Changed() {
				*message = ""
			}
			if date.FocusLeft() || date.Submitted() {
				if valid, ok := strictDateField(endpoint.date, dateFieldLayout); ok {
					endpoint.calendar = valid
				}
			}
		})
	})
}

func dateCalendar(c *ui.Context, endpoint *dateEndpoint, label string, disabled bool, message *string) {
	ui.Column(c).Grow(1).AlignItems(ui.Center).Disabled(disabled).Children(func() {
		calendar := ui.Calendar(c, &endpoint.calendar).Browse().Label(label)
		if !disabled && calendar.Changed() {
			endpoint.date = endpoint.calendar.Format(dateFieldLayout)
			*message = ""
		}
	})
}

func newDateDraft(value timeutil.QueryRangeOptions, resolved *query.RangeView, today time.Time) dateDraft {
	day := today.Format(dateFieldLayout)
	draft := dateDraft{
		start: dateEndpoint{date: day, clock: "00:00"}, end: dateEndpoint{date: day, clock: "23:59"},
		until: value.UntilNow,
	}
	if resolved != nil {
		if resolved.Granularity == string(timeutil.RangeDay) {
			draft.start.applyDay(resolved.From)
			draft.end.applyDay(resolved.To)
		} else {
			draft.start.applyMinute(resolved.StartLocal)
			draft.end.applyMinute(resolved.EndLocal)
		}
	}
	draft.start.applyDay(value.From)
	draft.end.applyDay(value.To)
	if value.StartAt != nil {
		draft.start.applyMinute(*value.StartAt)
	}
	if value.EndAt != nil {
		draft.end.applyMinute(*value.EndAt)
	}
	draft.start.calendar, _ = time.Parse(dateFieldLayout, draft.start.date)
	draft.end.calendar, _ = time.Parse(dateFieldLayout, draft.end.date)
	return draft
}

func (e *dateEndpoint) applyDay(raw *string) {
	if raw != nil {
		if day, err := timeutil.ParseCivilDate(*raw); err == nil && day.Year() >= 0 {
			e.date = day.Format(dateFieldLayout)
		}
	}
}

func (e *dateEndpoint) applyMinute(raw string) {
	day, clock, ok := strings.Cut(raw, "T")
	if !ok {
		return
	}
	if _, ok := strictDateField(day, dateFieldLayout); ok {
		e.date = day
	}
	if _, ok := strictDateField(clock, clockFieldLayout); ok {
		e.clock = clock
	}
}

func strictDateField(raw, layout string) (time.Time, bool) {
	parsed, err := time.Parse(layout, raw)
	return parsed, err == nil && parsed.Format(layout) == raw
}

func (d dateDraft) query(now time.Time, loc *time.Location, words dateRangeText) (timeutil.QueryRangeOptions, string) {
	var value timeutil.QueryRangeOptions
	if _, ok := strictDateField(d.start.date, dateFieldLayout); !ok {
		return value, words.badDate
	}
	if _, ok := strictDateField(d.start.clock, clockFieldLayout); !ok {
		return value, words.badClock
	}
	value.StartAt, value.UntilNow = dateValue(d.start.date+"T"+d.start.clock), d.until
	if !d.until {
		if _, ok := strictDateField(d.end.date, dateFieldLayout); !ok {
			return value, words.badDate
		}
		if _, ok := strictDateField(d.end.clock, clockFieldLayout); !ok {
			return value, words.badClock
		}
		value.EndAt = dateValue(d.end.date + "T" + d.end.clock)
		if *value.StartAt > *value.EndAt {
			return value, words.backwards
		}
	} else if *value.StartAt > now.In(loc).Format(dateFieldLayout+"T"+clockFieldLayout) {
		return value, words.backwards
	}
	if _, err := timeutil.ResolveQueryRange(value, now, loc); err != nil {
		return value, words.invalid
	}
	return value, ""
}

func dateTriggerLabels(value timeutil.QueryRangeOptions, resolved *query.RangeView, year int, text dateRangeText) (label, name string, selected bool) {
	switch {
	case value == (timeutil.QueryRangeOptions{}):
		return "", text.all, false
	case value.Days != nil:
		if *value.Days == 1 {
			label, name = text.today, text.today
		} else {
			label, name = fmt.Sprintf("%dd", *value.Days), fmt.Sprintf(text.lastDays, *value.Days)
		}
	case value.RollingHours != nil:
		label, name = "24h", text.rolling
	default:
		label, name = text.custom, text.custom
	}
	if resolved == nil {
		return label, name, true
	}
	start, end := dateDisplayBounds(resolved)
	startDay, startClock, _ := strings.Cut(start, "T")
	endDay, endClock, _ := strings.Cut(end, "T")
	full := outsideDateYear(startDay, year) || outsideDateYear(endDay, year)
	from, to := dateDisplayLabel(startDay, startClock, full), dateDisplayLabel(endDay, endClock, full)
	before := name
	switch {
	case from != "" && (value.UntilNow || to == ""):
		label, name = fmt.Sprintf(text.since, from), fmt.Sprintf(text.nameSince, name, from)
	case from != "" && from == to:
		label, name = from, fmt.Sprintf(text.nameSpan, name, from, to)
	case from != "" && to != "":
		name = fmt.Sprintf(text.nameSpan, name, from, to)
		if !full && startDay == endDay && endClock != "" {
			to = endClock
		}
		label = from + "–" + to
	}
	if value.Days != nil {
		if *value.Days == 1 {
			label = text.today
		} else {
			label = fmt.Sprintf("%dd", *value.Days)
		}
	} else if value.RollingHours != nil {
		label = "24h"
	}
	if from == "" && to != "" {
		label, name = to, fmt.Sprintf(text.nameSpan, before, "…", to)
	}
	return label, name, true
}

func dateDisplayBounds(resolved *query.RangeView) (start, end string) {
	if resolved.Granularity != string(timeutil.RangeDay) {
		return resolved.StartLocal, resolved.EndLocal
	}
	if resolved.From != nil {
		start = *resolved.From
	}
	if resolved.To != nil {
		end = *resolved.To
	}
	return start, end
}

func outsideDateYear(day string, year int) bool {
	d, ok := strictDateField(day, dateFieldLayout)
	return ok && d.Year() != year
}

func dateDisplayLabel(day, clock string, full bool) string {
	date, ok := strictDateField(day, dateFieldLayout)
	if !ok {
		return ""
	}
	layout := "1/2"
	if full {
		layout = "2006/1/2"
	}
	label := date.Format(layout)
	if clock != "" {
		label += " " + clock
	}
	return label
}

func dateValue[T any](v T) *T { return &v }
