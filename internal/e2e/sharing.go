package e2e

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/ywltby/tokenscope/internal/core/settings"
)

// A settings file or fixture marker can be briefly shared during an
// atomic replacement on Windows. Recover only that OS condition.
func retrySharing(ctx context.Context, fn func() error) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var last error
	for {
		if err := ctx.Err(); err != nil {
			if last != nil {
				return errors.Join(last, err)
			}
			return err
		}
		err := fn()
		if !isSharingViolation(err) {
			return err
		}
		last = err
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}

// Only retry an OS sharing conflict, never invalid settings/trace contents or
// other I/O failures. Check the caller's cancellation during the retry window.
func readWithSharingRetry[T any](ctx context.Context, read func() (T, error)) (T, error) {
	var result T
	err := retrySharing(ctx, func() error {
		var err error
		result, err = read()
		return err
	})
	return result, err
}

func loadBusinessSettings(ctx context.Context, path string) (settings.Settings, error) {
	return readWithSharingRetry(ctx, func() (settings.Settings, error) { return settings.Load(path) })
}

func readFixtureFile(ctx context.Context, path string) ([]byte, error) {
	return readWithSharingRetry(ctx, func() ([]byte, error) { return os.ReadFile(path) })
}
