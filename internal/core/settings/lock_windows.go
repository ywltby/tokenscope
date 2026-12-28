package settings

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"
)

// Both processes use the current user's settings path. No lock file or
// settings directory is needed before consent. A mutex belongs to an OS thread.
func lockProcessSettings(path string) (func(), error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(fmt.Sprintf("Local\\TokenScope-Settings-%x", sha256.Sum256([]byte(strings.ToLower(absolute)))))
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateMutex(nil, false, name)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, err
	}
	runtime.LockOSThread()
	result, err := windows.WaitForSingleObject(h, 10000)
	if err != nil || (result != windows.WAIT_OBJECT_0 && result != windows.WAIT_ABANDONED) {
		runtime.UnlockOSThread()
		windows.CloseHandle(h)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("设置文件正在使用，请稍后重试")
	}
	return func() { windows.ReleaseMutex(h); runtime.UnlockOSThread(); windows.CloseHandle(h) }, nil
}
