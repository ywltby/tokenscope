package timeutil

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// QueryRangeOptions contains the four mutually exclusive groups of query
// inputs. A nil pointer is absent; an explicitly supplied zero or empty
// string is still an input and is validated within its group.
type QueryRangeOptions struct {
	Days, RollingHours       *uint32
	From, To, StartAt, EndAt *string
	UntilNow                 bool
}

// RangeKind identifies the resolved filtering rule, not the input group:
// both a day preset and a day-aligned custom request can resolve to RangeDay.
type RangeKind string

const (
	RangeUnbounded RangeKind = "unbounded"
	RangeDay       RangeKind = "day"
	RangeInstant   RangeKind = "instant"
)

// QueryRange freezes filtering and the date span it covers at query creation.
type QueryRange struct {
	kind                     RangeKind
	loc                      *time.Location
	asOf                     time.Time
	from, to                 *time.Time // civil dates encoded at UTC midnight
	start                    time.Time
	endExclusive             *time.Time
	displayStart, displayEnd string
}

// Kind returns the granularity of the resolved range.
func (r QueryRange) Kind() RangeKind { return r.kind }

// DateBounds returns the local calendar endpoints, in ISO date format. In
// instant mode these are the dates covered, not the filtering boundaries.
// A missing/open endpoint is an empty string.
func (r QueryRange) DateBounds() (from, to string) {
	if r.from != nil {
		from = formatCivilDate(*r.from)
	}
	if r.to != nil {
		to = formatCivilDate(*r.to)
	}
	return from, to
}

// InstantBounds returns the inclusive start and optional exclusive end in
// instant mode. With a nil end, the inclusive limit is the frozen as-of time.
func (r QueryRange) InstantBounds() (start time.Time, endExclusive *time.Time, ok bool) {
	if r.kind != RangeInstant {
		return time.Time{}, nil, false
	}
	if r.endExclusive != nil {
		end := *r.endExclusive
		endExclusive = &end
	}
	return r.start, endExclusive, true
}

// InstantDisplay preserves the requested civil minute through gap/fold
// resolution while reporting the actual UTC endpoints used by the view.
func (r QueryRange) InstantDisplay() (startLocal, endLocal string, start, end time.Time, ok bool) {
	if r.kind != RangeInstant {
		return "", "", time.Time{}, time.Time{}, false
	}
	end = r.asOf
	if r.endExclusive != nil {
		end = r.endExclusive.Add(-time.Minute)
	}
	return r.displayStart, r.displayEnd, r.start, end, true
}

// Match applies the frozen range to an event's timestamp.
func (r QueryRange) Match(ts time.Time) bool {
	switch r.kind {
	case RangeUnbounded:
		return true
	case RangeDay:
		if ts.After(r.asOf) {
			return false
		}
		localDay := civilDate(ts.In(r.loc))
		return (r.from == nil || !localDay.Before(*r.from)) &&
			(r.to == nil || !localDay.After(*r.to))
	case RangeInstant:
		return !ts.After(r.asOf) && !ts.Before(r.start) &&
			(r.endExclusive == nil || ts.Before(*r.endExclusive))
	default:
		return false
	}
}

const (
	daysGroup    = "自然日预设（days）"
	dateGroup    = "自然日区间（from/to）"
	rollingGroup = "滚动窗口（rolling_hours）"
	customGroup  = "自定义时刻（start_at + end_at/until_now）"
)

// ResolveQueryRange resolves one input group in loc using the caller's single
// frozen as-of instant. Neither range resolution nor filtering reads the clock.
func ResolveQueryRange(opts QueryRangeOptions, asOf time.Time, loc *time.Location) (QueryRange, error) {
	if loc == nil {
		return QueryRange{}, errors.New("统计时区不能为空")
	}
	r := QueryRange{loc: loc, asOf: asOf.Round(0).UTC()}
	hasDateRange := opts.From != nil || opts.To != nil
	hasCustom := opts.StartAt != nil || opts.EndAt != nil || opts.UntilNow
	groups := make([]string, 0, 4)
	if opts.Days != nil {
		groups = append(groups, daysGroup)
	}
	if hasDateRange {
		groups = append(groups, dateGroup)
	}
	if opts.RollingHours != nil {
		groups = append(groups, rollingGroup)
	}
	if hasCustom {
		groups = append(groups, customGroup)
	}
	if len(groups) > 1 {
		return QueryRange{}, fmt.Errorf("时间参数只能选一组（互斥）：%s。四组分别为 %s、%s、%s、%s",
			strings.Join(groups, "、"), daysGroup, dateGroup, rollingGroup, customGroup)
	}
	today := civilDate(r.asOf.In(loc))
	switch {
	case len(groups) == 0:
		r.kind = RangeUnbounded
	case opts.Days != nil:
		days := max(*opts.Days, 1)
		back := days - 1
		// Match Jiff's civil span bound before converting to int.
		if back > 7_304_484 {
			return QueryRange{}, fmt.Errorf("近 %d 天的起始日期超出可表示范围", days)
		}
		from := today.AddDate(0, 0, -int(back))
		if !validCivilYear(from.Year()) {
			return QueryRange{}, fmt.Errorf("近 %d 天的起始日期超出可表示范围", days)
		}
		r.kind, r.from, r.to = RangeDay, &from, &today
	case hasDateRange:
		parseBound := func(raw *string) (*time.Time, error) {
			if raw == nil {
				return nil, nil
			}
			dt, err := parseCivilDateTime(*raw)
			if err != nil {
				return nil, fmt.Errorf("日期格式应为 YYYY-MM-DD（YYYYMMDD 也可）: %q（%w）", *raw, err)
			}
			day := civilDate(dt)
			return &day, nil
		}
		from, err := parseBound(opts.From)
		if err != nil {
			return QueryRange{}, err
		}
		to, err := parseBound(opts.To)
		if err != nil {
			return QueryRange{}, err
		}
		if from != nil && to != nil && from.After(*to) {
			return QueryRange{}, fmt.Errorf("起始日期晚于结束日期: %s > %s", formatCivilDate(*from), formatCivilDate(*to))
		}
		r.kind, r.from, r.to = RangeDay, from, to
	case opts.RollingHours != nil:
		hours := *opts.RollingHours
		if hours != 24 {
			return QueryRange{}, fmt.Errorf("滚动窗口只支持 24 小时（rolling_hours = %d）：界面只提供「过去 24 小时」，其它窗口请用自定义时刻区间", hours)
		}
		start := r.asOf.Add(-24 * time.Hour)
		if !validQueryTimestamp(start) {
			return QueryRange{}, errors.New("过去 24 小时的起点超出可表示范围")
		}
		from := civilDate(start.In(loc))
		r.kind, r.start, r.from, r.to = RangeInstant, start, &from, &today
		r.displayStart, r.displayEnd = formatCivilMinute(start.In(loc)), formatCivilMinute(r.asOf.In(loc))
	default:
		return resolveCustomRange(r, opts, today)
	}
	return r, nil
}

func resolveCustomRange(r QueryRange, opts QueryRangeOptions, today time.Time) (QueryRange, error) {
	if opts.StartAt == nil {
		return QueryRange{}, fmt.Errorf("自定义时刻区间需要起点：%s 允许的参数是 start_at +（end_at 或 until_now=true），当前缺少 start_at", customGroup)
	}
	startLocal, err := parseLocalMinute(*opts.StartAt, "start_at")
	if err != nil {
		return QueryRange{}, err
	}
	if opts.EndAt != nil && opts.UntilNow {
		return QueryRange{}, errors.New("自定义时刻区间的 end_at 与 until_now=true 互斥，二选一")
	}
	var endLocal time.Time
	if opts.EndAt != nil {
		endLocal, err = parseLocalMinute(*opts.EndAt, "end_at")
		if err != nil {
			return QueryRange{}, err
		}
	} else if !opts.UntilNow {
		return QueryRange{}, errors.New("自定义时刻区间需要终点：给出 end_at（用户选中的最后一分钟，含）或 until_now=true")
	}

	from, to := civilDate(startLocal), today
	if opts.EndAt != nil {
		to = civilDate(endLocal)
	}
	r.from, r.to = &from, &to

	midnight := startLocal.Hour() == 0 && startLocal.Minute() == 0
	lastMinute := opts.EndAt != nil && endLocal.Hour() == 23 && endLocal.Minute() == 59
	if midnight && (lastMinute || opts.UntilNow) {
		if from.After(to) {
			return QueryRange{}, fmt.Errorf("自定义区间的起始日期晚于结束日期: %s > %s", formatCivilDate(from), formatCivilDate(to))
		}
		r.kind = RangeDay
		return r, nil
	}

	start, err := ResolveLocalCompatible(startLocal, r.loc)
	if err != nil {
		return QueryRange{}, fmt.Errorf("本地时刻 start_at 换算为时刻失败（%s）：%w", formatCivilMinute(startLocal), err)
	}
	if !validQueryTimestamp(start) {
		return QueryRange{}, fmt.Errorf("本地时刻 start_at 超出可表示范围（%s）", formatCivilMinute(startLocal))
	}
	if start.After(r.asOf) {
		return QueryRange{}, fmt.Errorf("自定义时刻区间的起点晚于本次查询的时间基准（%s > %s）：起点不能在未来",
			*opts.StartAt, r.asOf.In(r.loc).Format(time.RFC3339Nano))
	}
	r.kind, r.start = RangeInstant, start.UTC()
	r.displayStart = formatCivilMinute(startLocal)
	if opts.EndAt == nil {
		r.displayEnd = formatCivilMinute(r.asOf.In(r.loc))
		return r, nil
	}
	r.displayEnd = formatCivilMinute(endLocal)

	// Advance the *civil* minute first. Adding a minute to the already-
	// resolved instant would exclude part of the final repeated DST hour.
	nextLocal := endLocal.Add(time.Minute)
	if !validCivilYear(nextLocal.Year()) {
		return QueryRange{}, errors.New("结束时刻加 1 分钟超出可表示范围")
	}
	end, err := ResolveLocalCompatible(nextLocal, r.loc)
	if err != nil {
		return QueryRange{}, fmt.Errorf("本地时刻 end_at + 1 分钟换算为时刻失败（%s）：%w", formatCivilMinute(nextLocal), err)
	}
	if !validQueryTimestamp(end) {
		return QueryRange{}, fmt.Errorf("本地时刻 end_at + 1 分钟超出可表示范围（%s）", formatCivilMinute(nextLocal))
	}
	if !start.Before(end) {
		return QueryRange{}, fmt.Errorf("自定义时刻区间的起点必须早于终点（含最后一分钟）：%s（结束于 %s）",
			formatCivilMinute(startLocal), formatCivilMinute(endLocal))
	}
	if !validQueryTimestamp(end.Add(-time.Minute)) {
		return QueryRange{}, errors.New("结束时刻换算超出可表示范围")
	}
	exclusive := end.UTC()
	r.endExclusive = &exclusive
	return r, nil
}

func validCivilYear(year int) bool { return year >= -9999 && year <= 9999 }

// Jiff reserves the maximum supported signed UTC offset at both ends so a
// timestamp can always be represented as a civil date, even after conversion.
var (
	earliestQueryTime = time.Date(-9999, time.January, 1, 0, 0, 0, 0, time.UTC).Add(25*time.Hour + 59*time.Minute + 59*time.Second)
	latestQueryTime   = time.Date(9999, time.December, 31, 23, 59, 59, 999_999_999, time.UTC).Add(-25*time.Hour - 59*time.Minute - 59*time.Second)
)

func validQueryTimestamp(ts time.Time) bool {
	return !ts.Before(earliestQueryTime) && !ts.After(latestQueryTime)
}

func civilDate(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func formatCivilDate(t time.Time) string {
	y, m, d := t.Date()
	if y < 0 {
		return fmt.Sprintf("-%06d-%02d-%02d", -y, m, d)
	}
	return fmt.Sprintf("%04d-%02d-%02d", y, m, d)
}

func formatCivilMinute(t time.Time) string {
	return fmt.Sprintf("%sT%02d:%02d", formatCivilDate(t), t.Hour(), t.Minute())
}

func parseLocalMinute(raw, field string) (time.Time, error) {
	dt, err := parseCivilDateTime(strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, fmt.Errorf("%s 应为统计时区本地时刻 YYYY-MM-DDTHH:MM：%q（%w）", field, raw, err)
	}
	return dt, nil
}

// parseCivilDateTime follows the Jiff civil parser's accepted shapes. The
// returned value uses UTC only as a container for the local calendar fields;
// numeric offsets/zone annotations are validated, not applied. Date-only
// values become midnight and precision beneath a minute is truncated.
func parseCivilDateTime(raw string) (time.Time, error) {
	p := civilParser{tail: raw}
	yearDigits := 4
	negative := false
	if p.eat('+') {
		yearDigits = 6
	} else if p.eat('-') {
		yearDigits, negative = 6, true
	}
	year, ok := p.digits(yearDigits)
	if !ok || year > 9999 || (negative && year == 0) {
		return time.Time{}, errors.New("无效年份")
	}
	if negative {
		year = -year
	}
	extended := p.eat('-')
	month, ok := p.digits(2)
	if !ok || (extended && !p.eat('-')) {
		return time.Time{}, errors.New("无效月份")
	}
	day, ok := p.digits(2)
	if !ok || month < 1 || month > 12 || day < 1 || day > 31 {
		return time.Time{}, errors.New("无效日期")
	}

	var hour, minute int
	if p.eat('T') || p.eat('t') || p.eat(' ') {
		hour, minute, ok = p.clock(23, 60, true)
		if !ok {
			return time.Time{}, errors.New("无效本地时刻")
		}
		if p.eat('Z') || p.eat('z') {
			return time.Time{}, errors.New("本地时刻不能包含 Z 偏移")
		}
		if p.eat('+') || p.eat('-') {
			if _, _, ok := p.clock(25, 59, true); !ok {
				return time.Time{}, errors.New("无效偏移")
			}
		}
	}
	if !p.annotations() {
		return time.Time{}, errors.New("无效日期时间后缀")
	}
	dt := time.Date(year, time.Month(month), day, hour, minute, 0, 0, time.UTC)
	if dt.Month() != time.Month(month) || dt.Day() != day {
		return time.Time{}, errors.New("无效日期")
	}
	return dt, nil
}

type civilParser struct{ tail string }

func (p *civilParser) eat(ch byte) bool {
	if len(p.tail) == 0 || p.tail[0] != ch {
		return false
	}
	p.tail = p.tail[1:]
	return true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func (p *civilParser) digits(n int) (int, bool) {
	if len(p.tail) < n {
		return 0, false
	}
	value := 0
	for i := 0; i < n; i++ {
		ch := p.tail[i]
		if !isDigit(ch) {
			return 0, false
		}
		value = value*10 + int(ch-'0')
	}
	p.tail = p.tail[n:]
	return value, true
}

func (p *civilParser) clock(maxHour, maxSecond int, subminute bool) (hour, minute int, ok bool) {
	hour, minute, _, _, ok = p.clockParts(maxHour, maxSecond, subminute)
	return hour, minute, ok
}

func (p *civilParser) clockParts(maxHour, maxSecond int, subminute bool) (hour, minute, second, nano int, ok bool) {
	hour, ok = p.digits(2)
	if !ok || hour > maxHour {
		return 0, 0, 0, 0, false
	}
	extended := p.eat(':')
	hasPair := func() bool {
		return len(p.tail) >= 2 && isDigit(p.tail[0]) && isDigit(p.tail[1])
	}
	if !extended && !hasPair() {
		return hour, 0, 0, 0, true
	}
	minute, ok = p.digits(2)
	if !ok || minute > 59 {
		return 0, 0, 0, 0, false
	}
	if !subminute || (extended && !p.eat(':')) || (!extended && !hasPair()) {
		return hour, minute, 0, 0, true
	}
	second, ok = p.digits(2)
	if !ok || second > maxSecond {
		return 0, 0, 0, 0, false
	}
	if p.eat('.') || p.eat(',') {
		digits := 0
		for digits < len(p.tail) && isDigit(p.tail[digits]) {
			if digits == 9 {
				return 0, 0, 0, 0, false
			}
			nano = nano*10 + int(p.tail[digits]-'0')
			digits++
		}
		if digits == 0 {
			return 0, 0, 0, 0, false
		}
		p.tail = p.tail[digits:]
		for ; digits < 9; digits++ {
			nano *= 10
		}
	}
	return hour, minute, second, nano, true
}

var (
	zoneAnnotation = regexp.MustCompile(`^[_\.a-zA-Z][_\.+\-0-9a-zA-Z]*(/[_\.a-zA-Z][_\.+\-0-9a-zA-Z]*)*$`)
	kvAnnotation   = regexp.MustCompile(`^[_a-z][_a-z0-9-]*=[a-zA-Z0-9]+(-[a-zA-Z0-9]+)*$`)
)

// annotations validates the RFC 9557 suffixes Jiff accepts. Their content is
// not used to choose a zone: the query's separately resolved loc is authority.
func (p *civilParser) annotations() bool {
	first := true
	for p.eat('[') {
		critical := p.eat('!')
		end := strings.IndexByte(p.tail, ']')
		if end < 0 {
			return false
		}
		value := p.tail[:end]
		p.tail = p.tail[end+1:]
		if first && (strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-")) {
			offset := civilParser{tail: value[1:]}
			if _, _, ok := offset.clock(25, 59, false); !ok || offset.tail != "" {
				return false
			}
		} else if !(first && zoneAnnotation.MatchString(value)) && (critical || !kvAnnotation.MatchString(value)) {
			return false
		}
		first = false
	}
	return p.tail == ""
}
