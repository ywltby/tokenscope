package timeutil

import (
	"encoding/binary"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"
)

const defaultTZ = "Asia/Shanghai"

// EffectiveTimezone preserves the user's "local" choice for future queries.
// Both the initial dashboard and settings must use the same fallback.
func EffectiveTimezone(saved *string) string {
	if saved != nil {
		if _, _, err := ResolveTZ(saved); err == nil {
			return *saved
		}
	}
	return defaultTZ
}

// ResolveTZ implements the explicit zone, local override, default priority.
// The explicit spelling is retained in the public label, even for an alias.
func ResolveTZ(explicit *string) (*time.Location, string, error) {
	return resolveTZ(explicit, func() (*time.Location, string, error) {
		return resolveSystemTZ(os.LookupEnv, systemLocalTZ)
	})
}

func resolveTZ(explicit *string, local func() (*time.Location, string, error)) (*time.Location, string, error) {
	if explicit == nil {
		return loadNamedTZ(defaultTZ)
	}
	if asciiLower(*explicit) == "local" {
		return local()
	}
	loc, _, err := loadNamedTZ(*explicit)
	if err != nil {
		return nil, "", err
	}
	return loc, *explicit, nil
}

func asciiLower(s string) string {
	for i := range len(s) {
		if s[i] >= 128 {
			return s
		}
	}
	return strings.ToLower(s)
}

func loadNamedTZ(name string) (*time.Location, string, error) {
	key := asciiLower(name)
	// Jiff exposes this special zone. It has UTC rules but no IANA name.
	if key == "etc/unknown" {
		return time.UTC, "local", nil
	}
	canonical, ok := ianaZoneNames[key]
	if !ok {
		return nil, "", fmt.Errorf("未知时区 %q", name)
	}
	loc, err := time.LoadLocation(canonical)
	if err != nil {
		return nil, "", fmt.Errorf("未知时区 %q: %w", name, err)
	}
	return loc, canonical, nil
}

func unknownLocalTZ() (*time.Location, string, error) {
	return time.UTC, "local", nil
}

func resolveSystemTZ(lookup func(string) (string, bool), platform func() (*time.Location, string, error)) (*time.Location, string, error) {
	value, set := lookup("TZ")
	if !set {
		return platform()
	}
	if value == "" {
		return time.UTC, "UTC", nil
	}
	// A leading colon bypasses POSIX parsing. The accepted overrides are
	// IANA identifiers and ordinary rules, so never open an arbitrary TZ path.
	path, named := strings.CutPrefix(value, ":")
	if !named {
		if loc := loadPOSIXTZ(value); loc != nil {
			return loc, "local", nil
		}
	}
	// For an explicit zoneinfo path, prefer the embedded named zone. This
	// retains the name for matching CCS daily rollups, even off Unix.
	name := path
	if i := strings.LastIndex(path, "zoneinfo/"); i >= 0 {
		name = path[i+len("zoneinfo/"):]
	}
	if loc, label, err := loadNamedTZ(name); err == nil {
		return loc, label, nil
	}
	// A malformed but present override masks the Windows key (or /etc).
	return unknownLocalTZ()
}

const (
	// A DST abbreviation must have explicit start and end rules. Otherwise
	// names such as EST5EDT go through IANA lookup, not Go's default DST rules.
	posixName        = `(?:[A-Za-z]{3,255}|<[A-Za-z0-9+-]{3,255}>)`
	posixClockSuffix = `(?::[0-5][0-9](?::[0-5][0-9])?)?`
	posixOffset      = `[+-]?(?:[01]?[0-9]|2[0-4])` + posixClockSuffix
	posixPositiveDay = `(?:0{0,2}[1-9]|0?[1-9][0-9]|[12][0-9]{2}|3(?:[0-5][0-9]|6[0-5]))`
	posixRuleTime    = `(?:/[+-]?(?:[0-9]{1,2}|0[0-9]{2}|1[0-5][0-9]|16[0-7])` + posixClockSuffix + `)?`
	posixDayRule     = `(?:J` + posixPositiveDay + `|0{1,3}|` + posixPositiveDay + `|M(?:0?[1-9]|1[0-2])\.[1-5]\.[0-6])` + posixRuleTime
)

var posixRule = regexp.MustCompile(`^` + posixName + posixOffset + `(?:` + posixName + `(?:` + posixOffset + `)?,` + posixDayRule + `,` + posixDayRule + `)?$`)

func loadPOSIXTZ(rule string) *time.Location {
	if !posixRule.MatchString(rule) {
		return nil
	}
	// Supply a minimal valid TZif v3 whose footer holds the rule. Regular
	// POSIX transitions use Go's standard library. Deliberately retain Go's
	// behavior for the accepted incompatibility with Jiff at year-end /
	// permanent DST boundaries (for example XXX-2<+01>-1,0/0,J365/23).
	const headerSize = 44
	var block [headerSize + 6 + 4]byte
	copy(block[:], "TZif3")
	binary.BigEndian.PutUint32(block[36:], 1) // one local time type, UTC
	binary.BigEndian.PutUint32(block[40:], 4) // abbreviation byte count
	copy(block[headerSize+6:], "UTC\x00")
	data := make([]byte, 0, len(block)*2+len(rule)+2)
	data = append(data, block[:]...) // required TZif v1 compatibility block
	data = append(data, block[:]...) // TZif v3 data block (no transitions)
	data = append(data, '\n')
	data = append(data, rule...)
	data = append(data, '\n')
	loc, err := time.LoadLocationFromTZData("local", data)
	if err != nil {
		return nil
	}
	return loc
}
