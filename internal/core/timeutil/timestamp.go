package timeutil

import (
	"errors"
	"fmt"
	"time"
)

const timestampMaxOffset = 25*3600 + 59*60 + 59

var (
	errTimestamp = errors.New("invalid source timestamp")
	timestampMin = time.Date(-9999, 1, 1, 0, 0, 0, 0, time.UTC).Add(timestampMaxOffset * time.Second)
	timestampMax = time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC).Add(-timestampMaxOffset * time.Second)
)

// ParseTimestamp reads the Temporal timestamp grammar used by the v0.11.0
// adapters. The explicit UTC offset, not an informational zone annotation,
// determines the instant. Leap seconds are clamped to second 59 as in Jiff.
func ParseTimestamp(raw string) (time.Time, error) {
	p := civilParser{tail: raw}
	yearDigits := 4
	negative := false
	if p.eat('+') {
		yearDigits = 6
	} else if p.eat('-') {
		yearDigits, negative = 6, true
	}
	year, ok := p.digits(yearDigits)
	if !ok || year > 9999 || negative && year == 0 {
		return time.Time{}, errTimestamp
	}
	if negative {
		year = -year
	}
	extended := p.eat('-')
	month, ok := p.digits(2)
	if !ok || month < 1 || month > 12 || extended && !p.eat('-') {
		return time.Time{}, errTimestamp
	}
	day, ok := p.digits(2)
	if !ok || day < 1 || day > 31 || !(p.eat('T') || p.eat('t') || p.eat(' ')) {
		return time.Time{}, errTimestamp
	}

	h, m, s, nano, ok := p.clockParts(23, 60, true)
	if !ok {
		return time.Time{}, errTimestamp
	}
	offset := 0
	if !(p.eat('Z') || p.eat('z')) {
		sign := 1
		if p.eat('-') {
			sign = -1
		} else if !p.eat('+') {
			return time.Time{}, errTimestamp
		}
		oh, om, os, fraction, ok := p.clockParts(25, 59, true)
		if !ok {
			return time.Time{}, errTimestamp
		}
		offset = oh*3600 + om*60 + os
		if fraction >= 500_000_000 {
			offset++
		}
		if offset > timestampMaxOffset {
			return time.Time{}, errTimestamp
		}
		offset *= sign
	}
	if !p.annotations() {
		return time.Time{}, errTimestamp
	}
	wall := time.Date(year, time.Month(month), day, h, m, min(s, 59), nano, time.UTC)
	if wall.Month() != time.Month(month) || wall.Day() != day {
		return time.Time{}, errTimestamp
	}
	instant := wall.Add(-time.Duration(offset) * time.Second)
	if instant.Before(timestampMin) || instant.After(timestampMax) {
		return time.Time{}, errTimestamp
	}
	return instant, nil
}

// FormatTimestampUTC preserves Jiff's canonical timestamp bytes. In
// particular, negative calendar years use a sign and six decimal digits.
func FormatTimestampUTC(ts time.Time) string {
	ts = ts.UTC()
	year := ts.Year()
	if year < 0 {
		return fmt.Sprintf("-%06d%s", -year, ts.Format("-01-02T15:04:05.999999999Z"))
	}
	return ts.Format(time.RFC3339Nano)
}

// TimestampFromUnixMillis converts WorkBuddy's unsigned epoch milliseconds
// without wrapping or accepting dates outside the old Jiff timestamp range.
func TimestampFromUnixMillis(ms uint64) (time.Time, error) {
	if ms > uint64(timestampMax.UnixMilli()) {
		return time.Time{}, errTimestamp
	}
	return time.UnixMilli(int64(ms)).UTC(), nil
}
