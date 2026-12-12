package e2e

import (
	"image"
	"image/color"
	"image/draw"
	"testing"
)

func TestAmbientSamplesTrackTheEdgeAcrossTheBackground(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 980, 620))
	for _, at := range []int{510, 568, 625} {
		draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{R: 200, G: 220, B: 240, A: 255}), image.Point{}, draw.Src)
		img.SetRGBA(at, 155, color.RGBA{R: 195, G: 210, B: 220, A: 255})
		if _, err := uiAmbientEdge(img, 155); err != nil {
			t.Errorf("isolated noise: %v", err)
		}
		draw.Draw(img, image.Rect(at, 0, 980, 620), image.NewUniform(color.RGBA{R: 204, G: 220, B: 240, A: 255}), image.Point{}, draw.Src)
		if e, err := uiAmbientEdge(img, 155); err == nil || e.X != at || e.Step != 4 || e.Left != 0 || e.Right != 0 {
			t.Errorf("edge at %d missed: %+v (%v)", at, e, err)
		}
	}
	if _, err := uiAmbientEdge(img, 1); err == nil {
		t.Error("out-of-bounds sample accepted")
	}
}
