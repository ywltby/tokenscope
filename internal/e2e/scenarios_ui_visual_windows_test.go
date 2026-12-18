package e2e

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestUIVisualScrollWaitsForPaintAndRecoversOvershoot(t *testing.T) {
	for _, tc := range []struct {
		name, label, role   string
		start, dy, boundary float64
		hiddenOnFirstRead   bool
	}{
		{"past heading", "Usage by model", "heading", -301.728271484375, 120, 135, false},
		{"under fixed bar", "Usage by model", "heading", 40, 120, 135, false},
		{"await visibility", "Usage by model", "heading", 94, 120, 135, true},
		{"approach heading", "Usage by model", "heading", 521, 120, 135, false},
		{"table near bottom", "Aggregation", "table", 578, 120, 215, false},
		{"return to top", "Usage summary", "heading", -751, -120, 71, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			win := Window{ID: 1, ContentBounds: Rect{Width: 1280, Height: 820}}
			var mu sync.Mutex
			y, next, stale := tc.start, tc.start, 0
			hidden := tc.hiddenOnFirstRead
			endpoint := startSeekTestServer(t, func(method string, params map[string]any) (any, error) {
				mu.Lock()
				defer mu.Unlock()
				switch method {
				case "windows":
					return map[string]any{"windows": []Window{win}}, nil
				case "tree":
					// Keep two reads on the previous frame after each wheel event.
					if stale > 0 {
						stale--
					} else {
						y = next
					}
					target := Node{ID: "target", Parent: "page", Role: tc.role, Label: tc.label, Bounds: Rect{X: 61, Y: y, Width: 900, Height: 23}}
					if y+target.Bounds.Height <= 0 || hidden {
						target.States = []string{"offscreen"}
					}
					if hidden {
						hidden = false
						stale = 1
					}
					return Tree{Window: win.ID, Nodes: []Node{
						{ID: "page", Role: "scroll", Label: "Usage summary", Bounds: win.ContentBounds},
						target,
						{ID: "chart", Role: "group", Label: tc.label, Bounds: Rect{Y: 94, Width: 900, Height: 320}},
					}}, nil
				case "input":
					events, _ := params["events"].([]any)
					for _, raw := range events {
						ev, _ := raw.(map[string]any)
						step, _ := ev["dy"].(float64)
						if stale > 0 || y != next || step == 0 || (step < 0) != (y < 53 || tc.dy < 0) ||
							ev["type"] != "wheel" || ev["precise"] != true {
							return nil, &ProtocolError{Code: "bad_step", Message: fmt.Sprintf("at y=%.2f pending=%.2f got %v", y, next, ev)}
						}
						next, stale = y-step, 2
						if tc.role == "table" {
							next = max(next, 180) // The page stops at the bottom.
						} else if tc.dy < 0 {
							next = min(next, 72)
						}
					}
					return struct{}{}, nil
				default:
					return nil, fmt.Errorf("unexpected method %s", method)
				}
			})
			s := &Session{Client: NewClient(endpoint, time.Second), Case: &Case{Ctx: t.Context()}, Window: win.ID}
			if err := uiVisualScroll(s, tc.label, tc.role, tc.dy, tc.boundary); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if stale > 0 || y != next || y < 53 || (tc.dy > 0 && y > tc.boundary) || (tc.dy < 0 && y < tc.boundary) {
				t.Fatalf("capture before target was in position: y=%.2f pending=%.2f", y, next)
			}
		})
	}
}
