package pricing

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

type timeRule struct {
	schedule *PriceSchedule
	period   *SchedulePeriod
}

func parseHHMM(s string) (int, bool) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return 0, false
	}
	hh, errH := strconv.Atoi(h)
	mm, errM := strconv.Atoi(m)
	if errH != nil || errM != nil || hh < 0 || hh >= 24 || mm < 0 || mm >= 60 {
		return 0, false
	}
	return hh*3600 + mm*60, true
}

var shortWeekday = [...]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

func normalizeWeekday(s string) (string, error) {
	s = strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, strings.TrimSpace(s))
	for i, day := range shortWeekday {
		if s == day || s == strings.ToLower(time.Weekday(i).String()) {
			return day, nil
		}
	}
	return "", fmt.Errorf("非法 weekday: %q", s)
}

func scheduleLocation(s *PriceSchedule) (*time.Location, error) {
	if s.Timezone == nil {
		return time.UTC, nil
	}
	if strings.EqualFold(*s.Timezone, "local") {
		return nil, fmt.Errorf("未知时区 %q", *s.Timezone)
	}
	loc, _, err := timeutil.ResolveTZ(s.Timezone)
	return loc, err
}

func matchingTimeRules(plan *PricePlan, at time.Time, basis uint64) []timeRule {
	var out []timeRule
	for i := range plan.Schedules {
		sched := &plan.Schedules[i]
		loc, err := scheduleLocation(sched)
		if err != nil {
			continue
		}
		local := at.In(loc)
		tod := local.Hour()*3600 + local.Minute()*60 + local.Second()
		wd := shortWeekday[local.Weekday()]
		hit := false
		for i := range sched.Periods {
			period := &sched.Periods[i]
			if period.Weekdays != nil && !slices.Contains(period.Weekdays, wd) {
				continue
			}
			start, startOK := parseHHMM(period.StartTime)
			end, endOK := parseHHMM(period.EndTime)
			if startOK && endOK && tod >= start && tod < end {
				out = append(out, timeRule{schedule: sched, period: period})
				hit = true
			}
		}
		if !hit {
			matched := selectSegmentIn(sched.Segments, basis)
			if ratesDeclared(&sched.Prices) || (matched != nil && ratesDeclared(&matched.Prices)) {
				out = append(out, timeRule{schedule: sched})
			}
		}
	}
	return out
}
