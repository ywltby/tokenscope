package theme

import (
	"sync"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/shader"
)

type glassSurface struct {
	tint ui.Color
	blur float32
}

// The glass plugin initializes an unrelated shader on import. Defer our
// material's shader until a frame is painted, after desktop preflight has
// run and an acceptance process has isolated the MyGo shader cache.
var blurBackdrop = sync.OnceValue(func() *shader.Shader {
	return shader.MustCompile(`package main
func Fragment(dst vec4, pos vec2) vec4 {
	return backdropAt(pos)
}
`)
})

// GlassSurface combines the backdrop blur and tint in one native material.
func GlassSurface(tint ui.Color, radius float32) ui.Material {
	return glassSurface{tint: tint, blur: radius}
}

func (s glassSurface) PaintMaterial(p *ui.Painter, box ui.Rect, radii [4]float32) {
	tint := s.tint
	if p.Preferences().ReduceTransparency {
		tint.A = 242
	} else if s.blur > 0 && box.W > 0 && box.H > 0 {
		// TokenScope surfaces use a uniform corner radius. The largest
		// radius also keeps the blur inside any more rounded corner.
		radius := max(radii[0], radii[1], radii[2], radii[3])
		blurBackdrop().Draw(p, box, shader.Options{Radius: radius, BackdropBlur: s.blur})
	}
	p.FillRadii(box, radii, tint)
}
