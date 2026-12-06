package sqliteengine

import (
	"errors"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
)

func TestRetryLockNeverStartsRetryWithInsufficientBudget(t *testing.T) {
	for _, transient := range []sqlite3.ErrorCode{sqlite3.BUSY, sqlite3.READONLY} {
		attempts := 0
		err := retryLock(time.Now().Add(retryDelay/2), func() error {
			attempts++
			return transient
		})
		if !errors.Is(err, transient) || attempts != 1 {
			t.Fatalf("error=%v attempts=%d, want %v after one attempt", err, attempts, transient)
		}
	}
}
