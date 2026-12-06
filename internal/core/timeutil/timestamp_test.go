package timeutil_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

// These acceptance/rejection results come from the pinned Jiff 0.2.37
// parser used by the unmodified v0.11.0 source adapters.
func TestParseEventTimestampMatchesPinnedJiff(t *testing.T) {
	valid := []struct{ raw, want string }{
		{"2024-03-10T02:05-04", "2024-03-10T06:05:00Z"},
		{"2024-03-10T02:05-04[America/New_York]", "2024-03-10T06:05:00Z"},
		{"2024-03-10t02:05:60,123456789z", "2024-03-10T02:05:59.123456789Z"},
		{"20240310 020506.001+040203.5", "2024-03-09T22:03:02.001Z"},
		{"-000001-02-03t04:05:06.700+00:00", "-000001-02-03T04:05:06.7Z"},
		{"2024-03-10T02Z", "2024-03-10T02:00:00Z"},
		{"2024-03-10T02:05:06-25:59:59.499999999", "2024-03-11T04:05:05Z"},
		{"2024-03-10T02:05:06+00:00[!America/Invisible]", "2024-03-10T02:05:06Z"},
		{"2024-03-10T02:05:06+00:00[u-ca=hebrew]", "2024-03-10T02:05:06Z"},
		{"2024-03-10T02:05:06+00:00[+02:30]", "2024-03-10T02:05:06Z"},
		{"2024-03-10T02:05:06+24:00", "2024-03-09T02:05:06Z"},
		{"-009999-01-02T01:59:59Z", "-009999-01-02T01:59:59Z"},
		{"9999-12-30T22:00:00.999999999Z", "9999-12-30T22:00:00.999999999Z"},
	}
	for _, tc := range valid {
		ts, err := timeutil.ParseTimestamp(tc.raw)
		if got := timeutil.FormatTimestampUTC(ts); err != nil || got != tc.want {
			t.Errorf("ParseTimestamp(%q) = %v (%q), want %q", tc.raw, err, got, tc.want)
		}
	}
	for _, raw := range []string{
		"2024-03-10T02:05:06-25:59:59.500",
		"2024-03-10T02:05:06+00:00[!u-ca=hebrew]",
		"2024-03-10T02:05:06+00:00[!x-example=hello]",
		"2024-03-10T02:05:06+00:00[+02:30:14]",
		"2024-03-10T02:05:06",
		"2024-03-10T02:05.1Z",
		"2024-03-10T02:05:06.1234567891Z",
		"2024-02-30T02:05Z",
		"2024-03-10T24Z",
		"2024-03-10T02:05:06+01:60",
		"-009999-01-02T01:59:58.999999999Z",
		"9999-12-30T22:00:01Z",
	} {
		if _, err := timeutil.ParseTimestamp(raw); err == nil {
			t.Errorf("accepted invalid/out-of-range source timestamp %q", raw)
		}
	}
}

func TestTimestampFromUnixMillisPreservesWorkBuddyBounds(t *testing.T) {
	for _, c := range []struct {
		ms   uint64
		want string
	}{
		{0, "1970-01-01T00:00:00Z"},
		{1700000000123, "2023-11-14T22:13:20.123Z"},
		{253402207200999, "9999-12-30T22:00:00.999Z"},
	} {
		ts, err := timeutil.TimestampFromUnixMillis(c.ms)
		if got := timeutil.FormatTimestampUTC(ts); err != nil || got != c.want {
			t.Errorf("%d ms: %q %v, want %q", c.ms, got, err, c.want)
		}
	}
	for _, ms := range []uint64{253402207201000, 1 << 63, ^uint64(0)} {
		if _, err := timeutil.TimestampFromUnixMillis(ms); err == nil {
			t.Errorf("out-of-range Unix milliseconds accepted: %d", ms)
		}
	}
}
