package windowstate

import (
	"sync"
	"unsafe"

	"github.com/egoist/mygo"
	"golang.org/x/sys/windows"
)

var (
	user32              = windows.NewLazySystemDLL("user32.dll")
	enumDisplayMonitors = user32.NewProc("EnumDisplayMonitors")
	getWindowRect       = user32.NewProc("GetWindowRect")
	getClientRect       = user32.NewProc("GetClientRect")
	setWindowPos        = user32.NewProc("SetWindowPos")
)

type winRect struct {
	left, top, right, bottom int32
}

func (r winRect) width() int64  { return int64(r.right) - int64(r.left) }
func (r winRect) height() int64 { return int64(r.bottom) - int64(r.top) }

var monitorCallback = sync.OnceValue(func() uintptr {
	return windows.NewCallback(func(_, _ uintptr, r *winRect, out *[]Rect) uintptr {
		*out = append(*out, Rect{X: float64(r.left), Y: float64(r.top), Width: float64(r.width()), Height: float64(r.height())})
		return 1
	})
})

func platformMonitors() []Rect {
	var out []Rect
	result, _, _ := enumDisplayMonitors.Call(0, 0, monitorCallback(), uintptr(unsafe.Pointer(&out)))
	if result == 0 {
		return nil
	}
	return out
}

func windowRects(hwnd uintptr) (outer, client winRect, ok bool) {
	if hwnd == 0 {
		return outer, client, false
	}
	outerOK, _, _ := getWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&outer)))
	clientOK, _, _ := getClientRect.Call(hwnd, uintptr(unsafe.Pointer(&client)))
	return outer, client, outerOK != 0 && clientOK != 0
}

func platformState(window *mygo.Window) State {
	outer, client, ok := windowRects(window.NativeHandle())
	if !ok {
		return State{}
	}
	return State{X: float64(outer.left), Y: float64(outer.top), Width: float64(client.width()), Height: float64(client.height())}
}

func platformRestore(window *mygo.Window, state State) bool {
	hwnd := window.NativeHandle()
	// MyGo's Windows process is per-monitor DPI-aware and its exported
	// Bounds uses DIPs. Stay in physical coordinates for the old snapshot.
	// A move across monitors may change the native chrome's size. Measure
	// it again after WM_DPICHANGED before applying the final client size.
	for range 2 {
		outer, client, ok := windowRects(hwnd)
		if !ok {
			return false
		}
		x, y, width, height, ok := nativePlacement(state, outer.width()-client.width(), outer.height()-client.height())
		if !ok {
			return false
		}
		if outer.left == x && outer.top == y && outer.width() == int64(width) && outer.height() == int64(height) {
			return true
		}
		const noZOrderOrActivate = 0x0004 | 0x0010
		result, _, _ := setWindowPos.Call(hwnd, 0, uintptr(x), uintptr(y), uintptr(width), uintptr(height), noZOrderOrActivate)
		if result == 0 {
			return false
		}
	}
	return true
}
