//go:build windows

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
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

func holdProbeReadFile(t *testing.T, path string) func() {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			if err := windows.CloseHandle(h); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(release)
	// Some opens can succeed despite a second-handle sharing restriction. An
	// exclusive byte-range lock then makes the read itself fail at offset zero.
	var offset windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &offset); err != nil {
		t.Fatal(err)
	}
	return release
}

func TestReportingZoneReadUnderWindowsSharing(t *testing.T) {
	for _, tc := range []struct {
		name string
		toml string
	}{
		{"short exclusive handle", "timezone = \"Asia/Tokyo\"\n"},
		{"invalid TOML", "timezone = [\n"},
		{"persistent exclusive handle", "timezone = \"Asia/Tokyo\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Case{Ctx: t.Context(), Data: testutil.RecycledTempDir(t)}
			path := uiSettingsPath(c)
			if err := os.WriteFile(path, []byte(tc.toml), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.name != "invalid TOML" {
				release := holdProbeReadFile(t, path)
				if _, err := settings.Load(path); !isSharingViolation(err) {
					t.Fatalf("fixture did not cause a wrapped Windows sharing violation: %v", err)
				}
				if tc.name == "short exclusive handle" {
					timer := time.AfterFunc(250*time.Millisecond, release)
					defer timer.Stop()
				}
			}
			err := waitForPersistedReportingZone(c, "Asia/Tokyo")
			switch tc.name {
			case "short exclusive handle":
				if err != nil {
					t.Fatalf("zone should be read after the exclusive handle closes: %v", err)
				}
			case "invalid TOML":
				if err == nil || !strings.Contains(err.Error(), "解析设置") || errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("malformed settings must fail with the parse error: %v", err)
				}
			case "persistent exclusive handle":
				if !isSharingViolation(err) || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("persistent sharing must fail with both the OS error and timeout: %v", err)
				}
			}
		})
	}
}

func TestContractTraceReadUnderWindowsSharing(t *testing.T) {
	c := &Case{Ctx: t.Context(), Root: testutil.RecycledTempDir(t)}
	path := filepath.Join(c.Root, "acceptance-trace.jsonl")
	if err := os.WriteFile(path, []byte("{\"event\":\"settings_read_waiting\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	release := holdProbeReadFile(t, path)
	if _, err := os.ReadFile(path); !isSharingViolation(err) {
		t.Fatalf("fixture did not lock trace: %v", err)
	}
	timer := time.AfterFunc(250*time.Millisecond, release)
	defer timer.Stop()
	if err := awaitEvent(c, "settings_read_waiting", 1); err != nil {
		t.Fatalf("trace should be read after the exclusive handle closes: %v", err)
	}
	if err := os.WriteFile(path, []byte("{incomplete JSON\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var parseErr *json.SyntaxError
	if err := awaitEvent(c, "settings_read_waiting", 1); !errors.As(err, &parseErr) {
		t.Fatalf("malformed trace must fail with the JSON error: %v", err)
	}
}

func TestSharingRetryRejectsAccessDenied(t *testing.T) {
	count := 0
	want := &os.PathError{Op: "open", Path: "synthetic", Err: windows.ERROR_ACCESS_DENIED}
	err := retrySharing(t.Context(), func() error {
		count++
		return want
	})
	if err != want || count != 1 {
		t.Fatalf("permission error must be returned after one attempt: %v (attempts=%d)", err, count)
	}
}
