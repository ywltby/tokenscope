package e2e

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"testing"
)

func TestContrastReadsPNGForBothThemes(t *testing.T) {
	for _, tc := range []struct {
		name               string
		base, border, text uint8
	}{
		{"light", 255, 145, 70},
		{"dark", 0, 100, 180},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := image.NewRGBA(image.Rect(0, 0, 12, 4))
			fill := func(r image.Rectangle, v uint8) {
				draw.Draw(img, r, &image.Uniform{C: color.RGBA{v, v, v, 255}}, image.Point{}, draw.Src)
			}
			fill(image.Rect(0, 0, 4, 4), tc.base)
			fill(image.Rect(4, 0, 8, 4), tc.border)
			fill(image.Rect(8, 0, 12, 4), tc.text)
			var b bytes.Buffer
			if err := png.Encode(&b, img); err != nil {
				t.Fatal(err)
			}
			bg := image.Rect(0, 0, 4, 4)
			for _, sample := range []struct {
				r   image.Rectangle
				min float64
			}{{image.Rect(4, 0, 8, 4), 3}, {image.Rect(8, 0, 12, 4), 4.5}} {
				got, err := MeasureContrast(bytes.NewReader(b.Bytes()), sample.r, bg)
				if err != nil || got < sample.min {
					t.Fatalf("ratio=%.3f (need %.1f): %v", got, sample.min, err)
				}
			}
			got, err := MeasureContrast(bytes.NewReader(b.Bytes()), bg, bg)
			if err != nil || got != 1 {
				t.Fatalf("identical color ratio=%v err=%v", got, err)
			}
			if _, err := MeasureContrast(bytes.NewReader(b.Bytes()), image.Rect(12, 0, 14, 2), bg); err == nil {
				t.Fatal("outside sample was accepted")
			}
		})
	}
}
