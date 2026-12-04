package e2e

import (
	"golang.org/x/sys/windows"
	"unsafe"
)

func uiHoldSettingsForRead(path string) (func(), error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, err
	}
	return func() { _ = windows.CloseHandle(handle) }, nil
}

func uiSystemReducedMotion() (bool, error) {
	var animate uint32
	readPreference := windows.NewLazySystemDLL("user32.dll").NewProc("SystemParametersInfoW")
	const getClientAreaAnimation = 0x1042
	ok, _, err := readPreference.Call(getClientAreaAnimation, 0, uintptr(unsafe.Pointer(&animate)), 0)
	if ok == 0 {
		return false, err
	}
	return animate == 0, nil
}
