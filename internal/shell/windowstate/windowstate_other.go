//go:build !windows

package windowstate

import "github.com/egoist/mygo"

func platformMonitors() []Rect {
	displays := mygo.Screen.Displays()
	rects := make([]Rect, 0, len(displays))
	for _, display := range displays {
		r := display.Bounds
		rects = append(rects, Rect{X: float64(r.X), Y: float64(r.Y), Width: float64(r.Width), Height: float64(r.Height)})
	}
	return rects
}

func platformState(window *mygo.Window) State {
	outer, client := window.Bounds(), window.ContentBounds()
	return State{X: float64(outer.X), Y: float64(outer.Y), Width: float64(client.Width), Height: float64(client.Height)}
}

func platformRestore(window *mygo.Window, state State) bool {
	x, y, width, height, ok := nativePlacement(state, 0, 0)
	if !ok {
		return false
	}
	window.SetPosition(int(x), int(y))
	window.SetContentSize(int(width), int(height))
	return true
}
