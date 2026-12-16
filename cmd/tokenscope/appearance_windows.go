package main

import (
	"unsafe"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"golang.org/x/sys/windows"
)

const (
	dwmImmersiveDarkLegacy = 19
	dwmImmersiveDark       = 20
	dwmBorderColor         = 34
	dwmCaptionColor        = 35
	dwmTextColor           = 36

	swpNoSize       = 0x0001
	swpNoMove       = 0x0002
	swpNoZOrder     = 0x0004
	swpNoActivate   = 0x0010
	swpFrameChanged = 0x0020
	rdwInvalidate   = 0x0001
	rdwUpdateNow    = 0x0100
	rdwFrame        = 0x0400
	wmNCActivate    = 0x0086
)

var (
	appearanceDWM     = windows.NewLazySystemDLL("dwmapi.dll")
	appearanceUser32  = windows.NewLazySystemDLL("user32.dll")
	dwmSetFrameAttr   = appearanceDWM.NewProc("DwmSetWindowAttribute")
	frameSetWindowPos = appearanceUser32.NewProc("SetWindowPos")
	frameRedrawWindow = appearanceUser32.NewProc("RedrawWindow")
	frameSendMessage  = appearanceUser32.NewProc("SendMessageW")
)

// The isolated acceptance build can record the writes alongside desktop samples.
var observeFrameWrite func(*mygo.Window, bool, uintptr, uint32, int32)

func colorREF(c ui.Color) uint32 {
	return uint32(c.R) | uint32(c.G)<<8 | uint32(c.B)<<16
}

// syncNativeFrame runs on the UI thread, including before the initial show.
func syncNativeFrame(w *mygo.Window, dark bool) {
	hwnd := w.NativeHandle()
	if hwnd == 0 {
		return
	}
	set := func(attr uintptr, value uint32) bool {
		hr, _, _ := dwmSetFrameAttr.Call(hwnd, attr, uintptr(unsafe.Pointer(&value)), unsafe.Sizeof(value))
		if observeFrameWrite != nil {
			observeFrameWrite(w, dark, attr, value, int32(hr))
		}
		return int32(hr) >= 0
	}
	flag := uint32(0)
	if dark {
		flag = 1
	}
	if !set(dwmImmersiveDark, flag) {
		set(dwmImmersiveDarkLegacy, flag)
	}
	p := theme.Palette(dark)
	// Win10 rejects these three Win11 attributes. COLORREF is opaque, so
	// composite the palette's hairline against the caption before packing.
	customCaption := set(dwmCaptionColor, colorREF(p.Canvas))
	set(dwmTextColor, colorREF(p.Text))
	set(dwmBorderColor, colorREF(p.ControlStroke.Over(p.Canvas)))

	frameSetWindowPos.Call(hwnd, 0, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoZOrder|swpNoActivate|swpFrameChanged)
	repaintFrameActivation(customCaption, w.IsVisible(), w.IsFocused(), func(active uintptr) {
		frameSendMessage.Call(hwnd, wmNCActivate, active, 0)
	})
	frameRedrawWindow.Call(hwnd, 0, 0, rdwFrame|rdwInvalidate|rdwUpdateNow)
}

// Windows 10 may keep the old background and glyphs even after the DWM
// flag and text have changed. Repeating its current activation is a no-op.
// Invalidate the cached appearance and immediately restore the real state
// with nonclient messages only. This never gives the window keyboard focus.
func repaintFrameActivation(customCaption, visible, focused bool, send func(uintptr)) {
	if customCaption || !visible {
		return
	}
	active := uintptr(0)
	if focused {
		active = 1
	}
	send(active ^ 1)
	send(active)
}
