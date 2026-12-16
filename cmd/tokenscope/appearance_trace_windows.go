//go:build acceptance

package main

import (
	"fmt"
	"os"
	"time"

	"github.com/egoist/mygo"
)

func init() {
	if os.Getenv("TOKENSCOPE_ACCEPTANCE_TEST_CASE") != "visual-frame" {
		return
	}
	observeFrameWrite = func(w *mygo.Window, dark bool, attr uintptr, value uint32, result int32) {
		fmt.Fprintf(os.Stderr, "frame at=%s hwnd=%d source=%s dark=%t visible=%t focused=%t attr=%d value=%#x hr=%#08x\n",
			time.Now().UTC().Format(time.RFC3339Nano), w.NativeHandle(), mygo.Theme.Source(), dark, w.IsVisible(), w.IsFocused(), attr, value, uint32(result))
	}
}
