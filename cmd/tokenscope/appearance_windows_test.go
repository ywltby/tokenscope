package main

import (
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestFrameRefreshRestoresActivationWithoutChangingFocus(t *testing.T) {
	for _, tc := range []struct {
		caption, visible, active bool
		want                     []uintptr
	}{
		{true, true, true, nil}, {false, false, false, nil},
		{false, true, true, []uintptr{0, 1}}, {false, true, false, []uintptr{1, 0}},
	} {
		var sent []uintptr
		repaintFrameActivation(tc.caption, tc.visible, tc.active, func(active uintptr) { sent = append(sent, active) })
		if !slices.Equal(sent, tc.want) {
			t.Errorf("caption=%v visible=%v active=%v: WM_NCACTIVATE %v, want %v", tc.caption, tc.visible, tc.active, sent, tc.want)
		}
	}
}

func TestFrameColorREFPacksOpaqueBGR(t *testing.T) {
	if got := colorREF(ui.RGBA(0x12, 0x34, 0x56, .5)); got != 0x00563412 {
		t.Fatalf("COLORREF = %#08x, want %#08x", got, 0x00563412)
	}
}
