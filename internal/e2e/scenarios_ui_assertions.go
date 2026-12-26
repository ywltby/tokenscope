package e2e

import (
	"encoding/json"
	"fmt"
	"image"
	"math"
	"strings"
	"time"
)

type uiGeometry struct{ Width, Height, DPI int }

func uiDecodeGeometry(raw []byte) (uiGeometry, error) {
	var size uiGeometry
	if err := json.Unmarshal(raw, &size); err != nil {
		return size, fmt.Errorf("decode native client geometry: %w", err)
	}
	if size.Width <= 0 || size.Height <= 0 || size.DPI <= 0 {
		return size, fmt.Errorf("invalid native client geometry: %+v", size)
	}
	return size, nil
}

func uiPixelRect(node, content Rect, pixels image.Rectangle) image.Rectangle {
	if content.Width <= 0 || content.Height <= 0 || pixels.Empty() {
		return image.Rectangle{}
	}
	sx := float64(pixels.Dx()) / content.Width
	sy := float64(pixels.Dy()) / content.Height
	left, top := node.X-content.X, node.Y-content.Y
	return image.Rect(
		pixels.Min.X+int(math.Floor(left*sx)), pixels.Min.Y+int(math.Floor(top*sy)),
		pixels.Min.X+int(math.Ceil((left+node.Width)*sx)), pixels.Min.Y+int(math.Ceil((top+node.Height)*sy)),
	).Intersect(pixels)
}

const uiLegacyIDEName = "Antigravity IDE 1.16.5"

var uiAppLabels = [...]string{"Claude Code", "Codex", "WorkBuddy", "WorkBuddy AI", "Antigravity CLI", uiLegacyIDEName, "CodeBuddy CLI", "ZCode", "DeepSeek Harness", "Xiaomi MiMo", "Qoder", "Qoder CN", "OpenCode"}

func uiValidateSources(nodes []Node, custom bool) error {
	switches := map[string]Node{}
	intervalY := -1.0
	reset := 0
	for _, n := range nodes {
		if n.Label == "Automatic read interval" {
			intervalY = n.Bounds.Y
		}
		switch strings.ToLower(n.Role) {
		case "switch":
			if _, dup := switches[n.Label]; dup {
				return fmt.Errorf("duplicate source switch: %s", n.Label)
			}
			switches[n.Label] = n
		case "textbox", "textfield":
			return fmt.Errorf("unexpected obsolete source path input: %s", n.Label)
		}
		if n.Label == "Reset to default" && n.Supports("press") {
			reset++
		}
	}
	if intervalY < 0 || len(switches) != len(uiAppLabels) {
		return fmt.Errorf("expected read interval and exactly %d app switches, got interval y=%g and %d switches", len(uiAppLabels), intervalY, len(switches))
	}
	prevY := intervalY
	for _, label := range uiAppLabels {
		n, ok := switches[label]
		if !ok || n.Bounds.Y <= prevY {
			return fmt.Errorf("switch %s missing or out of order: y=%g after y=%g", label, n.Bounds.Y, prevY)
		}
		prevY = n.Bounds.Y
	}
	if (!custom && reset != 0) || (custom && reset != 1) {
		return fmt.Errorf("unexpected reset count %d (custom configuration=%t)", reset, custom)
	}
	return nil
}

func uiFullReadDuration(visible, polling time.Duration) bool {
	return visible >= time.Second-polling
}
