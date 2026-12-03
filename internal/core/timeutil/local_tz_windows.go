//go:build windows

package timeutil

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getDynamicTimeZoneInformation = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetDynamicTimeZoneInformation")

// Layout of Win32 DYNAMIC_TIME_ZONE_INFORMATION, including its trailing
// one-byte BOOLEAN rather than the four-byte BOOL used by some APIs.
type dynamicTimeZoneInformation struct {
	bias                        int32
	standardName                [32]uint16
	standardDate                windows.Systemtime
	standardBias                int32
	daylightName                [32]uint16
	daylightDate                windows.Systemtime
	daylightBias                int32
	timeZoneKeyName             [128]uint16
	dynamicDaylightTimeDisabled uint8
}

func systemLocalTZ() (*time.Location, string, error) {
	if err := getDynamicTimeZoneInformation.Find(); err != nil {
		return unknownLocalTZ()
	}
	var info dynamicTimeZoneInformation
	status, _, _ := getDynamicTimeZoneInformation.Call(uintptr(unsafe.Pointer(&info)))
	const timeZoneIDInvalid = 0xffffffff
	if uint32(status) == timeZoneIDInvalid {
		return unknownLocalTZ()
	}
	return resolveWindowsLocal(windows.UTF16ToString(info.timeZoneKeyName[:]))
}
