//go:build windows

package e2e

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// No console is appropriate, but STARTF_USESHOWWINDOW with SW_HIDE
// suppresses the GUI process's first ShowWindow call as well.
func noLaunchConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

var (
	windowProbeMu         sync.Mutex
	windowProbePID        uint32
	windowProbeFound      bool
	user32                = windows.NewLazySystemDLL("user32.dll")
	enumWindows           = user32.NewProc("EnumWindows")
	windowOwner           = user32.NewProc("GetWindowThreadProcessId")
	processWindowCallback = windows.NewCallback(func(hwnd, _ uintptr) uintptr {
		var pid uint32
		windowOwner.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if pid == windowProbePID {
			windowProbeFound = true
			return 0
		}
		return 1
	})
)

// EnumWindows invokes the callback synchronously. The lock also allows
// tests to reuse the callback instead of allocating one on every poll.
func hasProcessWindow(pid int) bool {
	windowProbeMu.Lock()
	defer windowProbeMu.Unlock()
	windowProbePID, windowProbeFound = uint32(pid), false
	enumWindows.Call(processWindowCallback, 0)
	return windowProbeFound
}

func isSharingViolation(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
