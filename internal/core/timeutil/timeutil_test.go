package timeutil

import (
	"strings"
	"testing"
	"time"
)

func testPtr[T any](v T) *T { return &v }

func testInstant(t *testing.T, raw string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func testTZ(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, _, err := ResolveTZ(&name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestResolveTZDefaultExplicitAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input *string
		label string
	}{
		{"absent", nil, "Asia/Shanghai"},
		{"explicit alias kept", testPtr("US/Eastern"), "US/Eastern"},
		{"explicit spelling kept", testPtr("america/new_york"), "america/new_york"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, label, err := ResolveTZ(tc.input)
			if err != nil || loc == nil || label != tc.label {
				t.Fatalf("ResolveTZ(%v) = (%v, %q, %v), want label %q", tc.input, loc, label, err, tc.label)
			}
			wantOffset := 8 * 3600
			if tc.input != nil {
				wantOffset = -4 * 3600
			}
			_, offset := testInstant(t, "2026-08-02T00:00:00Z").In(loc).Zone()
			if offset != wantOffset {
				t.Fatalf("offset = %d, want %d", offset, wantOffset)
			}
		})
	}
	for _, raw := range []string{"", "Not/A_Real_TZ", " Asia/Shanghai "} {
		if _, _, err := ResolveTZ(&raw); err == nil {
			t.Errorf("explicit invalid time zone %q was treated as absent or accepted", raw)
		}
	}
}

func TestResolveWindowsLocalUsesSingleDefaultMapping(t *testing.T) {
	// Simulate the same Windows key in two territories. The Windows API
	// provides the key, never a locale-dependent choice of IANA rules.
	for _, tc := range []struct {
		territory string
		key       string
		want      string
	}{
		{"CN", "China Standard Time", "Asia/Shanghai"},
		{"HK", "China Standard Time", "Asia/Shanghai"},
		{"HK key case", "china standard time", "Asia/Shanghai"},
		{"HK unknown key", "Synthetic Unknown Windows Key", "local"},
	} {
		t.Run(tc.territory, func(t *testing.T) {
			calls := 0
			loc, label, err := resolveTZ(testPtr("LoCaL"), func() (*time.Location, string, error) {
				calls++
				return resolveWindowsLocal(tc.key)
			})
			if err != nil || loc == nil || calls != 1 || label != tc.want {
				t.Fatalf("local key=%q territory=%q got (%v, %q, %v), calls=%d, want %q", tc.key, tc.territory, loc, label, err, calls, tc.want)
			}
			if tc.want == "local" {
				if _, offset := testInstant(t, "2026-08-02T00:00:00Z").In(loc).Zone(); offset != 0 {
					t.Errorf("unknown Windows key did not use the Jiff UTC fallback rules")
				}
			} else if loc.String() != "Asia/Shanghai" {
				t.Errorf("mapped label was not backed by the Asia/Shanghai time rules: %v", loc)
			}
		})
	}
}

func TestLocalTZEnvironmentShadowsWindowsKey(t *testing.T) {
	for _, tc := range []struct {
		variable string
		present  bool
		label    string
		offset   int
		calls    int
	}{
		{"", false, "Asia/Shanghai", 8 * 3600, 1},
		{"", true, "UTC", 0, 0},
		{"America/New_York", true, "America/New_York", -4 * 3600, 0},
		{":America/New_York", true, "America/New_York", -4 * 3600, 0},
		{"EST5EDT,M3.2.0,M11.1.0", true, "local", -4 * 3600, 0},
		{"EST5EDTM3.2.0,M11.1.0", true, "local", 0, 0},
		{"EST5EDT", true, "EST5EDT", -4 * 3600, 0},
		{"GMT0", true, "local", 0, 0},
		{":GMT0", true, "GMT0", 0, 0},
	} {
		calls := 0
		loc, label, err := resolveSystemTZ(func(name string) (string, bool) {
			if name != "TZ" {
				t.Fatalf("queried unexpected environment key %q", name)
			}
			return tc.variable, tc.present
		}, func() (*time.Location, string, error) {
			calls++
			return resolveWindowsLocal("China Standard Time")
		})
		if err != nil || loc == nil || calls != tc.calls || label != tc.label {
			t.Fatalf("TZ=%q present=%t => loc=%v label=%q system calls=%d: %v", tc.variable, tc.present, loc, label, calls, err)
		}
		if _, actual := testInstant(t, "2026-08-02T00:00:00Z").In(loc).Zone(); actual != tc.offset {
			t.Errorf("TZ=%q offset=%d want=%d", tc.variable, actual, tc.offset)
		}
	}
}

func TestResolveLocalCompatibleGapAndFold(t *testing.T) {
	for _, tc := range []struct {
		zone, civil, want string
	}{
		{"America/New_York", "2026-03-08T02:30", "2026-03-08T03:30:00-04:00"},
		{"America/New_York", "2026-11-01T01:30", "2026-11-01T01:30:00-04:00"},
		{"America/New_York", "2026-03-08T01:59", "2026-03-08T01:59:00-05:00"},
		{"America/New_York", "2040-12-31T12:00", "2040-12-31T12:00:00-05:00"},
		{"Australia/Lord_Howe", "2026-10-04T02:15", "2026-10-04T02:45:00+11:00"},
		{"Pacific/Apia", "2011-12-30T12:00", "2011-12-31T12:00:00+14:00"},
	} {
		t.Run(tc.zone+"/"+tc.civil, func(t *testing.T) {
			civil, err := time.Parse("2006-01-02T15:04", tc.civil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ResolveLocalCompatible(civil, testTZ(t, tc.zone))
			if err != nil || got.Format(time.RFC3339) != tc.want {
				t.Fatalf("resolve %s %s = (%s, %v), want %s", tc.zone, tc.civil, got.Format(time.RFC3339), err, tc.want)
			}
		})
	}
}

func TestResolveQueryRangeMutualExclusion(t *testing.T) {
	loc := testTZ(t, "Asia/Shanghai")
	asOf := testInstant(t, "2026-08-02T04:00:00Z")
	days, rolling := testPtr(uint32(7)), testPtr(uint32(24))
	from, start, end := testPtr("2026-08-01"), testPtr("2026-08-01T09:00"), testPtr("2026-08-01T18:00")
	for _, tc := range []struct {
		option   QueryRangeOptions
		conflict [2]string
	}{
		{QueryRangeOptions{Days: days, From: from}, [2]string{"days", "from/to"}},
		{QueryRangeOptions{Days: days, RollingHours: rolling}, [2]string{"days", "rolling_hours"}},
		{QueryRangeOptions{Days: days, StartAt: start, UntilNow: true}, [2]string{"days", "until_now"}},
		{QueryRangeOptions{To: from, RollingHours: rolling}, [2]string{"from/to", "rolling_hours"}},
		{QueryRangeOptions{From: from, StartAt: start, EndAt: end}, [2]string{"from/to", "start_at"}},
		{QueryRangeOptions{RollingHours: rolling, StartAt: start, EndAt: end}, [2]string{"rolling_hours", "end_at"}},
	} {
		_, err := ResolveQueryRange(tc.option, asOf, loc)
		if err == nil || !strings.Contains(err.Error(), tc.conflict[0]) || !strings.Contains(err.Error(), tc.conflict[1]) {
			t.Errorf("groups %v = %v, want error naming both groups", tc.conflict, err)
		}
	}

	for _, tc := range []struct {
		name string
		opts QueryRangeOptions
	}{
		{"rolling 0", QueryRangeOptions{RollingHours: testPtr(uint32(0))}},
		{"rolling 12", QueryRangeOptions{RollingHours: testPtr(uint32(12))}},
		{"rolling 25", QueryRangeOptions{RollingHours: testPtr(uint32(25))}},
		{"missing custom end", QueryRangeOptions{StartAt: start}},
		{"missing custom start", QueryRangeOptions{EndAt: end}},
		{"missing start with until", QueryRangeOptions{UntilNow: true}},
		{"two custom ends", QueryRangeOptions{StartAt: start, EndAt: end, UntilNow: true}},
		{"empty present from", QueryRangeOptions{From: testPtr("")}},
		{"empty present start", QueryRangeOptions{StartAt: testPtr(""), EndAt: end}},
		{"empty present end", QueryRangeOptions{StartAt: start, EndAt: testPtr("")}},
		{"date reversed", QueryRangeOptions{From: testPtr("2026-08-02"), To: from}},
		{"invalid date", QueryRangeOptions{From: testPtr("2026-02-29")}},
		{"invalid local timestamp", QueryRangeOptions{StartAt: testPtr("2026/08/01 09:00"), EndAt: end}},
		{"Zulu is not civil", QueryRangeOptions{StartAt: testPtr("2026-08-01T09:00Z"), EndAt: end}},
		{"Zulu is not date input", QueryRangeOptions{From: testPtr("2026-08-01T09:00Z")}},
		{"invalid custom end", QueryRangeOptions{StartAt: start, EndAt: testPtr("2026-08-01T08:59")}},
		{"future instant start", QueryRangeOptions{StartAt: testPtr("2026-08-02T12:01"), UntilNow: true}},
		{"future midnight until now", QueryRangeOptions{StartAt: testPtr("2026-08-03T00:00"), UntilNow: true}},
		{"unrepresentable days", QueryRangeOptions{Days: testPtr(^uint32(0))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ResolveQueryRange(tc.opts, asOf, loc); err == nil {
				t.Fatal("invalid range returned no error")
			}
		})
	}
}

func TestResolveQueryRangeCalendarAndWholeDayProjection(t *testing.T) {
	loc := testTZ(t, "Asia/Shanghai")
	asOf := testInstant(t, "2026-08-02T04:00:00Z")
	for _, tc := range []struct {
		name, from, to string
		options        QueryRangeOptions
	}{
		{"preset", "2026-07-27", "2026-08-02", QueryRangeOptions{Days: testPtr(uint32(7))}},
		{"explicit preset zero", "2026-08-02", "2026-08-02", QueryRangeOptions{Days: testPtr(uint32(0))}},
		{"open end", "2026-08-01", "", QueryRangeOptions{From: testPtr("20260801")}},
		{"open start", "", "2026-08-02", QueryRangeOptions{To: testPtr("2026-08-02")}},
		{"date ignores accepted time and numeric offset", "2026-08-01", "", QueryRangeOptions{From: testPtr("2026-08-01T23:30-08:00")}},
		{"whole day", "2026-08-01", "2026-08-01", QueryRangeOptions{StartAt: testPtr("2026-08-01T00:00"), EndAt: testPtr("2026-08-01T23:59")}},
		{"whole days until", "2026-08-01", "2026-08-02", QueryRangeOptions{StartAt: testPtr("2026-08-01T00:00"), UntilNow: true}},
		{"date-only custom is midnight", "2026-08-01", "2026-08-02", QueryRangeOptions{StartAt: testPtr("2026-08-01"), UntilNow: true}},
		{"local seconds are truncated", "2026-08-01", "2026-08-01", QueryRangeOptions{StartAt: testPtr(" 2026-08-01T00:00:59.123 "), EndAt: testPtr("2026-08-01T23:59:59.999+05:30")}},
		{"explicit future day is legal", "2026-08-03", "2026-08-03", QueryRangeOptions{StartAt: testPtr("2026-08-03T00:00"), EndAt: testPtr("2026-08-03T23:59")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ResolveQueryRange(tc.options, asOf, loc)
			if err != nil || r.Kind() != RangeDay {
				t.Fatalf("range kind = %v, err=%v, want natural day", r.Kind(), err)
			}
			from, to := r.DateBounds()
			if from != tc.from || to != tc.to {
				t.Errorf("date bounds = [%q, %q], want [%q, %q]", from, to, tc.from, tc.to)
			}
		})
	}
}

func TestResolveQueryRangeInstantAndDSTBounds(t *testing.T) {
	loc := testTZ(t, "America/New_York")
	asOf := testInstant(t, "2026-11-02T04:00:00Z")
	for _, tc := range []struct {
		localStart, localEnd, from, to, start, end string
	}{
		{"2026-03-08T02:30", "2026-03-08T04:00", "2026-03-08", "2026-03-08", "2026-03-08T07:30:00Z", "2026-03-08T08:01:00Z"},
		{"2026-11-01T01:30", "2026-11-01T01:59", "2026-11-01", "2026-11-01", "2026-11-01T05:30:00Z", "2026-11-01T07:00:00Z"},
		{"2026-08-01T00:01", "2026-08-01T23:59", "2026-08-01", "2026-08-01", "2026-08-01T04:01:00Z", "2026-08-02T04:00:00Z"},
		{"2026-08-01T00:00", "2026-08-01T23:58", "2026-08-01", "2026-08-01", "2026-08-01T04:00:00Z", "2026-08-02T03:59:00Z"},
		{"2026-08-01T00:00", "2026-08-02T00:00", "2026-08-01", "2026-08-02", "2026-08-01T04:00:00Z", "2026-08-02T04:01:00Z"},
		{"2026-08-01T09:00", "2026-08-01T09:00", "2026-08-01", "2026-08-01", "2026-08-01T13:00:00Z", "2026-08-01T13:01:00Z"},
	} {
		t.Run(tc.localStart+"/"+tc.localEnd, func(t *testing.T) {
			opts := QueryRangeOptions{StartAt: &tc.localStart, EndAt: &tc.localEnd}
			r, err := ResolveQueryRange(opts, asOf, loc)
			if err != nil || r.Kind() != RangeInstant {
				t.Fatalf("range kind = %v, err=%v, want instant", r.Kind(), err)
			}
			start, end, ok := r.InstantBounds()
			from, to := r.DateBounds()
			if !ok || !start.Equal(testInstant(t, tc.start)) || end == nil || !end.Equal(testInstant(t, tc.end)) || from != tc.from || to != tc.to {
				t.Fatalf("instant bounds = [%v,%v), covers [%q,%q], valid=%v", start, end, from, to, ok)
			}
			if r.Match(start.Add(-time.Nanosecond)) || !r.Match(start) || !r.Match(end.Add(-time.Nanosecond)) || r.Match(*end) {
				t.Errorf("instant minute inclusion changed at endpoint")
			}
		})
	}

	emptyGap := QueryRangeOptions{StartAt: testPtr("2026-03-08T02:30"), EndAt: testPtr("2026-03-08T03:00")}
	if _, err := ResolveQueryRange(emptyGap, asOf, loc); err == nil {
		t.Error("compatible gap shifted start past end but reversed interval was accepted")
	}
}

func TestResolveQueryRangeFreezesAsOf(t *testing.T) {
	loc := testTZ(t, "Asia/Shanghai")
	asOf := testInstant(t, "2026-08-02T04:00:00.000000123Z")
	for _, tc := range []struct {
		name string
		opts QueryRangeOptions
		kind RangeKind
	}{
		{"all", QueryRangeOptions{}, RangeUnbounded},
		{"one civil day", QueryRangeOptions{Days: testPtr(uint32(1))}, RangeDay},
		{"open civil range", QueryRangeOptions{From: testPtr("2026-08-02")}, RangeDay},
		{"fixed custom ends later today", QueryRangeOptions{StartAt: testPtr("2026-08-02T09:00"), EndAt: testPtr("2026-08-02T16:00")}, RangeInstant},
		{"until now", QueryRangeOptions{StartAt: testPtr("2026-08-02T09:00"), UntilNow: true}, RangeInstant},
		{"rolling", QueryRangeOptions{RollingHours: testPtr(uint32(24))}, RangeInstant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ResolveQueryRange(tc.opts, asOf, loc)
			if err != nil || r.Kind() != tc.kind {
				t.Fatalf("range kind = %v, err=%v, want %v", r.Kind(), err, tc.kind)
			}
			if !r.Match(asOf) || r.Match(asOf.Add(time.Nanosecond)) != (tc.kind == RangeUnbounded) {
				t.Fatalf("match at asOf=%v and at asOf+1ns=%v", r.Match(asOf), r.Match(asOf.Add(time.Nanosecond)))
			}
			if tc.name == "rolling" || tc.name == "until now" {
				start, end, ok := r.InstantBounds()
				if !ok || end != nil || !r.Match(start) || r.Match(start.Add(-time.Nanosecond)) {
					t.Fatalf("expected inclusive lower and implicit frozen upper bound: (%v,%v,%v)", start, end, ok)
				}
				if tc.name == "rolling" && !start.Equal(asOf.Add(-24*time.Hour)) {
					t.Errorf("rolling start %v != asOf-24h", start)
				}
			}
			if tc.name == "one civil day" {
				midnight := testInstant(t, "2026-08-01T16:00:00Z")
				if !r.Match(midnight) || r.Match(midnight.Add(-time.Nanosecond)) {
					t.Errorf("civil-day midnight did not use the query time zone")
				}
			}
		})
	}
}

func TestResolveRollingHoursCrossDSTKeepsElapsed24Hours(t *testing.T) {
	loc := testTZ(t, "America/New_York")
	asOf := testInstant(t, "2026-03-08T16:00:00.010Z")
	r, err := ResolveQueryRange(QueryRangeOptions{RollingHours: testPtr(uint32(24))}, asOf, loc)
	if err != nil {
		t.Fatal(err)
	}
	start, end, ok := r.InstantBounds()
	if !ok || end != nil || !start.Equal(testInstant(t, "2026-03-07T16:00:00.010Z")) {
		t.Fatalf("rolling start=%v end=%v ok=%v, must be elapsed 24h", start, end, ok)
	}
}
