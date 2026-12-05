package e2e

import (
	"context"
	"errors"
	"time"
)

// A settings file or fixture marker can be briefly shared during an
// atomic replacement on Windows. Recover only that OS condition.
func retrySharing(ctx context.Context, fn func() error) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if !isSharingViolation(err) {
			return err
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}
