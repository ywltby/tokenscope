package theme

import (
	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
)

type glassSurface struct {
	blur glass.Blur
	tint ui.Color
}

// GlassSurface combines the backdrop blur and tint in one native material.
func GlassSurface(tint ui.Color, radius float32) ui.Material {
	return glassSurface{blur: glass.Blur{Radius: radius}, tint: tint}
}

func (s glassSurface) PaintMaterial(p *ui.Painter, box ui.Rect, radii [4]float32) {
	tint := s.tint
	if p.Preferences().ReduceTransparency {
		tint.A = 242
	} else {
		s.blur.PaintMaterial(p, box, radii)
	}
	p.FillRadii(box, radii, tint)
}
