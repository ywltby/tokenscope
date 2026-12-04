package e2e

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
)

// PixelContrast computes WCAG sRGB contrast for two composited screenshot pixels.
func PixelContrast(foreground, background color.Color) float64 {
	luminance := func(c color.Color) float64 {
		n := color.NRGBAModel.Convert(c).(color.NRGBA)
		toLinear := func(b uint8) float64 {
			s := float64(b) / 255
			if s <= 0.04045 {
				return s / 12.92
			}
			return math.Pow((s+0.055)/1.055, 2.4)
		}
		return .2126*toLinear(n.R) + .7152*toLinear(n.G) + .0722*toLinear(n.B)
	}
	a, b := luminance(foreground), luminance(background)
	return (max(a, b) + .05) / (min(a, b) + .05)
}

// MeasureContrast samples the dominant opaque colors in bounded PNG regions.
// For a text sample the caller selects an interior glyph region, not its box.
func MeasureContrast(r io.Reader, foreground, background image.Rectangle) (float64, error) {
	img, err := png.Decode(r)
	if err != nil {
		return 0, err
	}
	fg, err := dominantPixel(img, foreground)
	if err != nil {
		return 0, err
	}
	bg, err := dominantPixel(img, background)
	if err != nil {
		return 0, err
	}
	return PixelContrast(fg, bg), nil
}
func dominantPixel(img image.Image, box image.Rectangle) (color.NRGBA, error) {
	if box.Empty() || !box.In(img.Bounds()) {
		return color.NRGBA{}, fmt.Errorf("sample %v outside PNG %v", box, img.Bounds())
	}
	pixels := map[uint32]int{}
	var winner uint32
	count := 0
	for y := box.Min.Y; y < box.Max.Y; y++ {
		for x := box.Min.X; x < box.Max.X; x++ {
			v := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			if v.A != 255 {
				return color.NRGBA{}, fmt.Errorf("PNG sample at %d,%d is not composited", x, y)
			}
			key := uint32(v.R)<<16 | uint32(v.G)<<8 | uint32(v.B)
			pixels[key]++
			if pixels[key] > count || (pixels[key] == count && key < winner) {
				winner, count = key, pixels[key]
			}
		}
	}
	return color.NRGBA{R: uint8(winner >> 16), G: uint8(winner >> 8), B: uint8(winner), A: 255}, nil
}
