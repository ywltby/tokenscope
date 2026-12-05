package pricinghttp

import (
	"fmt"
	"time"

	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

// SnapshotTimestamp writes the legacy RFC 9557 zoned sync timestamp.
func SnapshotTimestamp(now time.Time) (string, error) {
	local := "local"
	loc, name, err := timeutil.ResolveTZ(&local)
	if err != nil {
		return "", err
	}
	return formatSnapshotTimestamp(now, loc, name), nil
}

func formatSnapshotTimestamp(now time.Time, loc *time.Location, name string) string {
	t := now.In(loc)
	date := t.Format("2006-01-02T15:04:05.999999999")
	if name == "local" && loc == time.UTC {
		return date + "Z[Etc/Unknown]"
	}
	_, seconds := t.Zone()
	sign := "+"
	if seconds < 0 {
		sign, seconds = "-", -seconds
	}
	minutes := (seconds + 30) / 60
	offset := fmt.Sprintf("%s%02d:%02d", sign, minutes/60, minutes%60)
	if name == "local" {
		name = offset
	}
	return date + offset + "[" + name + "]"
}
