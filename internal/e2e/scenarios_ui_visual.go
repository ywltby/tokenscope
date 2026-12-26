package e2e

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

const desktopVisualScenario = "ui-visual"

// uiVisual compares the painted client and the OS-composited window. The
// latter is essential on Windows 10, where reading a DWM flag is not proof
// that the visible caption was repainted.
func uiVisual(c *Case) error {
	if err := uiSeed(c, func(s *settings.Settings) {
		s.UI.ViewFilters = &settings.ViewFilters{By: "model", Agent: "all"}
		// Exercise all ten logos, including the opt-in IDE, in this isolated fixture.
		s.Sources.AntigravityIDE = &settings.SourceConfig{Enabled: true, AutoDiscover: true}
	}); err != nil {
		return err
	}
	models := []string{"claude-haiku-4-5-20251001", "claude-sonnet-4-5-20250929", "claude-opus-4-1-20250805"}
	var prices strings.Builder
	for _, model := range models {
		fmt.Fprintf(&prices, "[[model]]\nprefix = %q\ninput = 3\noutput = 15\ncache_write = 3.75\ncache_read = 0.3\n", model)
	}
	if err := os.WriteFile(filepath.Join(c.Data, "pricing.toml"), []byte(prices.String()), 0600); err != nil {
		return err
	}
	for i := range 6 {
		name := fmt.Sprintf("visual-project-%d", i)
		usage := map[string]int{"input_tokens": 95000 + 5000*i, "output_tokens": 17 + 50*i, "cache_read_input_tokens": 4154938}
		if err := uiClaudeUsageEvent(uiDefaultClaude(c), name, name, models[i%len(models)], time.Now().Add(-time.Minute), usage); err != nil {
			return err
		}
	}
	s, err := c.Start(map[string]string{"TOKENSCOPE_ACCEPTANCE_TEST_CASE": "visual-frame"})
	if err != nil {
		return err
	}
	if err = uiVisualSequence(s); err != nil {
		return err
	}

	if err = uiWaitRequests(s, 6, 12*time.Second); err != nil {
		return err
	}
	for _, mode := range []string{"light", "dark"} {
		caption := "Light"
		if mode == "dark" {
			caption = "Dark"
		}
		if err = uiSetFrameTheme(s, caption, mode); err != nil {
			return err
		}
		for _, size := range [][2]int{{1280, 820}, {980, 620}} {
			if err = uiVisualSize(s, mode, size); err != nil {
				return err
			}
		}
	}
	return uiClose(s)
}

func uiVisualSize(s *Session, mode string, size [2]int) error {
	c := s.Case
	tag := fmt.Sprintf("%s-%dx%d", mode, size[0], size[1])
	if _, err := uiResize(s, size[0], size[1]); err != nil {
		return err
	}
	if err := uiVisualScroll(s, "Usage summary", "heading", -120, 71); err != nil {
		return err
	}
	if err := s.Move(float64(size[0])/2, 21); err != nil {
		return err
	}
	if _, err := s.Wait("Cache write 0 tokens"); err != nil {
		return err
	}
	win, err := uiWindow(s)
	if err != nil {
		return err
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	brand, brandOK := uiNamedRole(nodes, "TokenScope", "text")
	nav, navOK := uiNamedRole(nodes, "Main navigation", "radioGroup")
	appearance, appearanceOK := uiNamedRole(nodes, "Theme", "radioGroup")
	_, brandY := brand.Bounds.Center()
	_, navY := nav.Bounds.Center()
	_, appearanceY := appearance.Bounds.Center()
	if !brandOK || !navOK || !appearanceOK ||
		math.Abs(nav.Bounds.X-brand.Bounds.X-brand.Bounds.Width-16) > 1 ||
		math.Abs(navY-brandY) > 1 || math.Abs(appearanceY-brandY) > 1 ||
		math.Abs(win.ContentBounds.Width-appearance.Bounds.X-appearance.Bounds.Width-20) > 1 {
		return fmt.Errorf("%s top bar should group brand/navigation on the left and keep theme on the right: %v / %v / %v",
			tag, brand.Bounds, nav.Bounds, appearance.Bounds)
	}
	c.Record("top_bar_layout_"+tag, map[string]Rect{"brand": brand.Bounds, "pages": nav.Bounds, "theme": appearance.Bounds})
	for _, name := range []string{"Estimated cost", "Total tokens", "Requests", "Cache hit rate"} {
		if _, ok := uiMetric(nodes, name); !ok {
			return fmt.Errorf("%s KPI %q has no left-aligned value", tag, name)
		}
	}
	client, err := uiCapturePNG(s, "dashboard-"+tag+".png")
	if err != nil {
		return err
	}
	content := Rect{Width: win.ContentBounds.Width, Height: win.ContentBounds.Height}
	refresh, ok := uiNamedRole(nodes, "Refresh", "button")
	if !ok {
		return fmt.Errorf("%s missing refresh button", tag)
	}
	stroke, text, err := uiControlContrast(client, uiPixelRect(refresh.Bounds, content, client.Bounds()))
	if err != nil || stroke < 3 || text < 4.5 {
		return fmt.Errorf("%s refresh button outline %.2f:1 and text %.2f:1: %v", tag, stroke, text, err)
	}
	c.Record("refresh_contrast_"+tag, map[string]float64{"outline": stroke, "text": text})
	if err = uiAppIconPixels(c, tag, mode == "dark", nodes, client, content); err != nil {
		return err
	}
	// At minimum width the app selector now reaches the ambient sample
	// strip. The shorter grouping selector leaves the entire strip clear.
	filter, ok := uiNamedRole(nodes, "By app", "radio")
	if !ok {
		return fmt.Errorf("%s: no grouping filter for background sampling", tag)
	}
	if err = uiCheckAmbient(c, tag, mode == "dark", size, client, uiPixelRect(filter.Bounds, content, client.Bounds())); err != nil {
		return err
	}

	if _, err = uiInspectFrame(s, "window-"+tag, tag, mode); err != nil {
		return err
	}
	if err = uiVisualScroll(s, "Usage by model", "heading", 120, 135); err != nil {
		return err
	}
	nodes, err = s.Tree()
	if err != nil {
		return err
	}
	title, titleOK := uiNamedRole(nodes, "Usage by model", "heading")
	plot, plotOK := uiNamedRole(nodes, "Usage by model plot", "group")
	if !titleOK || !plotOK || plot.Bounds.Y < title.Bounds.Y+title.Bounds.Height {
		return fmt.Errorf("%s chart title and plot should not overlap: %+v / %+v", tag, title.Bounds, plot.Bounds)
	}
	if err = s.Capture("chart-" + tag); err != nil {
		return err
	}
	if err = uiVisualScroll(s, "Aggregation", "table", 120, 215); err != nil {
		return err
	}
	if err = s.Capture("tables-" + tag); err != nil {
		return err
	}
	if err = uiSettingsSection(s, "Data sources"); err != nil {
		return err
	}
	if err = uiSourceToggle(s, "Codex", false); err != nil {
		return err
	}
	if err = uiVisualSettle(c); err != nil {
		return err
	}
	sw, err := uiWaitNode(s, "off Codex switch", func(n Node) bool { return n.Label == "Codex" && n.Role == "switch" })
	if err != nil {
		return err
	}
	image, err := uiCapturePNG(s, "sources-"+tag+".png")
	if err != nil {
		return err
	}
	r := uiPixelRect(sw.Bounds, Rect{Width: win.ContentBounds.Width, Height: win.ContentBounds.Height}, image.Bounds())
	ratio, err := uiSwitchContrast(image, r)
	if err != nil {
		return err
	}
	c.Record("off_switch_contrast_"+tag, ratio)
	minimum := 3.0
	if mode == "dark" {
		minimum = 3.2
	}
	if ratio < minimum {
		return fmt.Errorf("%s off switch has contrast %.2f:1, want at least %.1f:1", tag, ratio, minimum)
	}
	if err = uiSourceToggle(s, "Codex", true); err != nil {
		return err
	}
	if size[0] == 1280 {
		for _, section := range []string{"General", "Usage data", "Pricing", "Proxy", "Appearance", "About"} {
			if err = s.Press(section); err != nil {
				return err
			}
			if err = s.Capture("settings-" + strings.ReplaceAll(strings.ToLower(section), " ", "-") + "-" + mode); err != nil {
				return err
			}
		}
	}
	return s.Press("Summary")
}

func uiVisualScroll(s *Session, label, role string, dy, boundary float64) error {
	win, err := uiWindow(s)
	if err != nil {
		return err
	}
	const barBottom = 53
	var before businessScrollPos
	var retryAfter time.Time
	return uiEventually(s.Case.Ctx, 6*time.Second, "scroll to "+label, func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		// An offscreen heading can be above the viewport after a delayed
		// frame. Use its position to steer, but never capture it as visible.
		step := dy
		for _, n := range nodes {
			if n.Label != label || n.Role != role {
				continue
			}
			y := n.Bounds.Y
			if (dy > 0 && y >= barBottom && y <= boundary) || (dy < 0 && y >= boundary) {
				return businessInWindow(n, win), nil
			}
			if dy > 0 {
				step = y - (barBottom+boundary)/2
			} else {
				step = min(dy, y-boundary)
			}
			break
		}
		// Wait for the previous precise step to paint before sending another.
		pos := businessScrollSnapshot(nodes, "", win)
		if pos == before && time.Now().Before(retryAfter) {
			return false, nil
		}
		before, retryAfter = pos, time.Now().Add(400*time.Millisecond)
		return false, s.scrollPrecise(12, win.ContentBounds.Height/2, 0, step)
	})
}

func uiVisualSettle(c *Case) error {
	timer := time.NewTimer(230 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-c.Ctx.Done():
		return c.Ctx.Err()
	}
}

func uiAppIconPixels(c *Case, tag string, dark bool, nodes []Node, img image.Image, content Rect) error {
	ink := theme.Palette(dark).TextSecondary
	counts := make(map[string]int)
	for _, app := range uiAppLabels {
		n, ok := uiNamedRole(nodes, app, "radio")
		if !ok || n.Description != app {
			return fmt.Errorf("%s icon %q missing its accessible label/tooltip", tag, app)
		}
		r := uiPixelRect(n.Bounds, content, img.Bounds())
		// These desktop logos have their own tile. Check both colors so
		// a plain monochrome glyph or the control background cannot pass.
		var tile color.NRGBA
		switch app {
		case "ZCode":
			tile = color.NRGBA{R: 11, G: 11, B: 11, A: 255}
		case "Xiaomi MiMo":
			tile = color.NRGBA{A: 255}
		case "DeepSeek Harness":
			tile = color.NRGBA{R: 250, G: 250, B: 250, A: 255}
		case uiLegacyIDEName:
			tile = color.NRGBA{R: 20, G: 32, B: 51, A: 255}
		case "OpenCode":
			tile = color.NRGBA{R: 31, G: 31, B: 31, A: 255}
		case "Qoder", "Qoder CN":
			tile = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
		}
		tilePixels := 0
		for y := r.Min.Y + r.Dy()/4; y < r.Max.Y-r.Dy()/4; y++ {
			for x := r.Min.X + r.Dx()/4; x < r.Max.X-r.Dx()/4; x++ {
				p := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
				if tile.A != 0 && uiSameColor(p, tile, 5) {
					tilePixels++
				}
				switch app {
				case "Codex":
					if uiSameColor(p, color.NRGBA{R: ink.R, G: ink.G, B: ink.B, A: 255}, 4) {
						counts[app]++
					}
				case "Claude Code":
					if int(p.R)-int(p.G) > 50 && p.R > 160 {
						counts[app]++
					}
				case "WorkBuddy", "WorkBuddy AI":
					if int(p.G)-int(p.R) > 65 && p.G > 145 {
						counts[app]++
					}
				case "CodeBuddy CLI":
					// Blue-violet to teal, with a white glyph.
					if int(p.B)-int(p.R) > 60 && p.B > 145 && p.R < 140 {
						counts[app]++
					}
				case "Xiaomi MiMo":
					if uiSameColor(p, color.NRGBA{R: 255, G: 242, B: 228, A: 255}, 5) {
						counts[app]++
					}
				case "DeepSeek Harness":
					if uiSameColor(p, color.NRGBA{R: 48, G: 52, B: 61, A: 255}, 5) {
						counts[app]++
					}
				case "ZCode":
					if uiSameColor(p, color.NRGBA{R: 255, G: 255, B: 255, A: 255}, 4) {
						counts[app]++
					}

				case "Antigravity CLI":
					if int(p.B)-int(p.R) > 65 && p.B > 180 {
						counts[app]++
					}
				case uiLegacyIDEName:
					// Dark roundel with a pale arch and blue terminal badge.
					if p.R > 200 && p.G > 220 && p.B > 235 {
						counts[app]++
					}
				case "OpenCode":
					if uiSameColor(p, color.NRGBA{R: 210, G: 210, B: 210, A: 255}, 5) {
						counts[app]++
					}
				case "Qoder", "Qoder CN":
					if p.R < 110 && p.G < 110 && p.B < 110 {
						counts[app]++
					}
				}
			}
		}
		if tile.A != 0 && tilePixels < 5 {
			return fmt.Errorf("%s %s icon has only %d expected background pixels", tag, app, tilePixels)
		}
		if counts[app] < 5 {
			return fmt.Errorf("%s %s icon has only %d expected ink pixels", tag, app, counts[app])
		}
	}
	c.Record("app_icon_pixels_"+tag, counts)
	return nil
}

func uiSwitchContrast(img image.Image, r image.Rectangle) (float64, error) {
	y := r.Min.Y + r.Dy()/2
	track, err := dominantPixel(img, image.Rect(r.Min.X+r.Dx()*2/3, y-2, r.Min.X+r.Dx()*5/6, y+3))
	if err != nil {
		return 0, err
	}
	back, err := dominantPixel(img, image.Rect(r.Min.X-8, y-2, r.Min.X-3, y+3))
	if err != nil {
		return 0, err
	}
	return PixelContrast(track, back), nil
}
