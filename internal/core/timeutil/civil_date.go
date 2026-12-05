package timeutil

import "time"

// ParseCivilDate reads the same grammar as Jiff's civil Date, including an
// optional wall time or numeric offset, neither of which changes the date.
func ParseCivilDate(raw string) (time.Time, error) {
	dt, err := parseCivilDateTime(raw)
	if err != nil {
		return time.Time{}, err
	}
	return civilDate(dt), nil
}

// FormatCivilDate formats the provided civil fields as Jiff does. It does not
// change the time zone before reading those fields.
func FormatCivilDate(t time.Time) string { return formatCivilDate(t) }
