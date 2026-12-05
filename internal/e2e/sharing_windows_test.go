//go:build windows

package e2e

import (
	"fmt"
	"testing"

	"golang.org/x/sys/windows"
)

func TestOnlyTransientWindowsShareViolationsAreRetried(t *testing.T) {
	attempts := 0
	err := retrySharing(t.Context(), func() error {
		attempts++
		if attempts < 3 {
			return fmt.Errorf("atomic settings replacement in progress: %w", windows.ERROR_SHARING_VIOLATION)
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
	attempts = 0
	err = retrySharing(t.Context(), func() error { attempts++; return windows.ERROR_ACCESS_DENIED })
	if err == nil || attempts != 1 {
		t.Fatalf("permanent error retried: attempts=%d err=%v", attempts, err)
	}
}
