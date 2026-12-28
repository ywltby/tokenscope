// The setup-only helper lives in NSIS's private plug-in directory. It never
// accepts a settings path, a revision or a consent decision on the command line.
package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"github.com/ywltby/tokenscope/internal/app/installerconsent"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"golang.org/x/sys/windows"
)

// Must match the handle order in TSBeginConsent.
const (
	signalReady = iota
	signalCommit
	signalCancel
	signalFailed
	signalNeedsReview
	signalAccept
	signalCount
)

func main() { os.Exit(run(os.Args[1:])) }

// Duplicate unnamed handles from the actual parent only. No persistent
// identifier, second-instance forwarding or global consent event is involved.
func connect(args []string) (parent windows.Handle, signals [signalCount]windows.Handle, err error) {
	if len(args) != signalCount {
		return 0, signals, windows.ERROR_INVALID_PARAMETER
	}
	parent, err = windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_DUP_HANDLE, false, uint32(os.Getppid()))
	if err != nil {
		return
	}
	for i, value := range args {
		var h uint64
		h, err = strconv.ParseUint(value, 10, 32)
		if err == nil && h == 0 {
			err = windows.ERROR_INVALID_HANDLE
		}
		if err == nil {
			access := uint32(windows.EVENT_MODIFY_STATE)
			if i == signalCommit || i == signalCancel || i == signalAccept {
				access = windows.SYNCHRONIZE
			}
			err = windows.DuplicateHandle(parent, windows.Handle(h), windows.CurrentProcess(), &signals[i], access, false, 0)
		}
		if err != nil {
			break
		}
	}
	return
}

func run(args []string) int {
	parent, signals, err := connect(args)
	if parent != 0 {
		defer windows.CloseHandle(parent)
	}
	for _, h := range signals {
		if h != 0 {
			defer windows.CloseHandle(h)
		}
	}
	if err != nil {
		return 2
	}
	ready, commit := signals[signalReady], signals[signalCommit]
	cancel, failed := signals[signalCancel], signals[signalFailed]
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return 2
	}
	path := filepath.Join(home, ".tokenscope", "settings.toml")
	// The wizard owns the only UI. Do not accept a pre-signalled decision,
	// or a commit while the user is still reading the license.
	reviewWaits := []windows.Handle{parent, cancel, commit, signals[signalAccept]}
	if n, e := windows.WaitForMultipleObjects(reviewWaits, false, 0); e != nil || n != uint32(windows.WAIT_TIMEOUT) {
		return 2
	}
	cancelled := false
	session, err := installerconsent.Review(path, func() bool {
		if windows.SetEvent(signals[signalNeedsReview]) != nil {
			return false
		}
		n, e := windows.WaitForMultipleObjects(reviewWaits, false, windows.INFINITE)
		cancelled = e == nil && (n == windows.WAIT_OBJECT_0 || n == windows.WAIT_OBJECT_0+1)
		return e == nil && n == windows.WAIT_OBJECT_0+3
	})
	if cancelled {
		return 1
	}
	if err != nil {
		return 2
	}
	defer session.Cancel()
	waits := []windows.Handle{parent, cancel, commit}
	// A premature signal cannot stand in for a later successful install.
	if n, e := windows.WaitForMultipleObjects(waits, false, 0); e != nil || n != uint32(windows.WAIT_TIMEOUT) {
		return 2
	}
	if windows.SetEvent(ready) != nil {
		return 2
	}
	for {
		n, e := windows.WaitForMultipleObjects(waits, false, windows.INFINITE)
		if e != nil || n != windows.WAIT_OBJECT_0+2 {
			return 1
		}
		err = session.Commit()
		if err == nil {
			if windows.SetEvent(ready) != nil {
				return 3
			}
			return 0
		}
		if errors.Is(err, settings.ErrConsentChanged) || windows.SetEvent(failed) != nil {
			return 3
		}
		// Retry only on another explicit request from this same wizard.
	}
}
