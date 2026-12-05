//go:build acceptance && windows

package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"golang.org/x/sys/windows"
)

func requestInstance(cfg *acceptance.Config, show func()) (func(), bool, error) {
	return lockIsolatedInstance(cfg.Root, func() { mygo.RunOnMain(show) })
}

// The production MyGo lock creates a second file-backed AF_UNIX endpoint.
// The acceptance root may have only the validated automation endpoint.
// Preserve the same one-owner/raise behavior with per-root kernel objects,
// without adding another reparse point or contacting a production instance.
func lockIsolatedInstance(root string, show func()) (func(), bool, error) {
	key := sha256.Sum256([]byte(strings.ToLower(root)))
	name := fmt.Sprintf("Local\\TokenScope.Acceptance.%x", key[:16])
	eventName, err := windows.UTF16PtrFromString(name + ".Raise")
	if err != nil {
		return nil, false, err
	}
	mutName, err := windows.UTF16PtrFromString(name + ".Owner")
	if err != nil {
		return nil, false, err
	}
	raise, err := windows.CreateEvent(nil, 0, 0, eventName)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, false, err
	}
	owner, err := windows.CreateMutex(nil, false, mutName)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		err = windows.SetEvent(raise)
		_ = windows.CloseHandle(owner)
		_ = windows.CloseHandle(raise)
		return nil, false, err
	}
	if err != nil {
		_ = windows.CloseHandle(raise)
		return nil, false, err
	}
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(owner)
		_ = windows.CloseHandle(raise)
		return nil, false, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			state, err := windows.WaitForMultipleObjects([]windows.Handle{stop, raise}, false, windows.INFINITE)
			if err != nil || state != windows.WAIT_OBJECT_0+1 {
				return
			}
			show()
		}
	}()
	return sync.OnceFunc(func() {
		_ = windows.SetEvent(stop)
		<-done
		_ = windows.CloseHandle(stop)
		_ = windows.CloseHandle(owner)
		_ = windows.CloseHandle(raise)
	}), true, nil
}
