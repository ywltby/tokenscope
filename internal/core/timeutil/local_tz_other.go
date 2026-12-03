//go:build !windows

package timeutil

import (
	"os"
	"strings"
	"time"
)

func systemLocalTZ() (*time.Location, string, error) {
	const path = "/etc/localtime"
	if target, err := os.Readlink(path); err == nil {
		if i := strings.LastIndex(target, "zoneinfo/"); i >= 0 {
			if loc, label, err := loadNamedTZ(target[i+len("zoneinfo/"):]); err == nil {
				return loc, label, nil
			}
		}
	}
	if data, err := os.ReadFile(path); err == nil {
		if loc, err := time.LoadLocationFromTZData("local", data); err == nil {
			return loc, "local", nil
		}
	}
	return unknownLocalTZ()
}
