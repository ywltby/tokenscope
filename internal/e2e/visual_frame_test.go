package e2e

import (
	"image"
	"image/color"
	"image/draw"
	"testing"
)

func TestCaptionChecksTheTextAndEachButton(t *testing.T) {
	for _, dark := range []bool{false, true} {
		bg, ink := color.White, color.Black
		if dark {
			bg, ink = ink, bg
		}
		img := image.NewRGBA(image.Rect(0, 0, 980, 620))
		paint := func(r image.Rectangle, c color.Color) {
			draw.Draw(img, r, image.NewUniform(c), image.Point{}, draw.Src)
		}
		paint(img.Bounds(), bg)
		parts := []image.Rectangle{image.Rect(34, 10, 94, 13)}
		for i := range 3 {
			cx := 980 - 23 - 46*i
			parts = append(parts, image.Rect(cx-5, 14, cx+5, 15))
		}
		for _, rect := range parts {
			paint(rect, ink)
		}
		if _, err := uiCaptionPixels(img, 96, dark); err != nil {
			t.Fatal(err)
		}
		if _, err := uiCaptionPixels(img, 96, !dark); err == nil {
			t.Fatal("opposite caption color accepted")
		}
		for _, rect := range parts {
			paint(rect, bg)
			if _, err := uiCaptionPixels(img, 96, dark); err == nil {
				t.Errorf("caption accepted without ink in %v", rect)
			}
			paint(rect, ink)
		}
		paint(image.Rect(27, 4, 128, 26), ink)
		if _, err := uiCaptionPixels(img, 96, dark); err == nil {
			t.Error("stale text backplate counted as a glyph")
		}
	}
}
