package source

import (
	"time"

	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

// ParseTimestamp normalizes a source timestamp to an instant using the
// timestamp syntax accepted by the corresponding v0.11 adapters.
func ParseTimestamp(raw string) (time.Time, error) {
	return timeutil.ParseTimestamp(raw)
}
