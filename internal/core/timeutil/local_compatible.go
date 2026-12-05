package timeutil

import (
	"errors"
	"time"
)

// ResolveLocalCompatible interprets the calendar fields of civil in loc,
// disregarding civil's zone. It uses the earlier instant in a fold and the
// pre-transition offset in a gap, which moves the wall time forward by the
// size of the gap. These are Jiff's compatible disambiguation rules.
func ResolveLocalCompatible(civil time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		return time.Time{}, errors.New("本地时刻换算需要统计时区")
	}
	y, m, d := civil.Date()
	h, min, s := civil.Clock()
	wall := time.Date(y, m, d, h, min, s, civil.Nanosecond(), time.UTC)

	// An offset is smaller than two days throughout the IANA data and
	// supported POSIX specifications. This window covers both occurrences
	// even when a rule jumps by almost an entire day.
	const lookAround = 48 * time.Hour
	probe, end := wall.Add(-lookAround), wall.Add(lookAround)
	var first, inGap time.Time
	var found, foundGap bool
	for {
		current := probe.In(loc)
		_, offset := current.Zone()
		_, next := current.ZoneBounds()
		mapped := wall.Add(-time.Duration(offset) * time.Second)
		// ZoneBounds is a hint outside actual changes in recurring rules.
		// Confirm the inverse by asking for the offset at the candidate instant.
		_, mappedOffset := mapped.In(loc).Zone()
		if !mapped.Before(wall.Add(-lookAround)) && !mapped.After(end) &&
			mappedOffset == offset &&
			(!found || mapped.Before(first)) {
			first, found = mapped, true
		}
		if next.IsZero() {
			break
		}
		if !next.After(probe) {
			// Go's recurring-rule lookup may use a synthetic 365-day year
			// boundary even in leap years. Advance to the real UTC boundary
			// and keep using Go's exact offsets; do not adjust any rule.
			next = time.Date(probe.UTC().Year()+1, 1, 1, 0, 0, 0, 0, time.UTC)
			if span := next.Sub(probe); span <= 0 || span > 24*time.Hour {
				return time.Time{}, errors.New("统计时区的转换边界无法推进")
			}
		}
		if next.After(end) {
			break
		}
		_, before := next.Add(-time.Nanosecond).In(loc).Zone()
		_, after := next.In(loc).Zone()
		if after > before {
			beforeWall := next.Add(time.Duration(before) * time.Second)
			afterWall := next.Add(time.Duration(after) * time.Second)
			if !wall.Before(beforeWall) && wall.Before(afterWall) {
				inGap, foundGap = wall.Add(-time.Duration(before)*time.Second), true
			}
		}
		probe = next
	}
	if found {
		return first.In(loc), nil
	}
	if foundGap {
		return inGap.In(loc), nil
	}
	return time.Time{}, errors.New("本地时刻超出统计时区的可解析范围")
}
