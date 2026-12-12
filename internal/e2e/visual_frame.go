package e2e

import (
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// The window helper samples the owned HWND before and after activation,
// then after several composition passes. No sample is selected by theme.
type captionSample struct {
	At                        time.Time
	Phase                     string
	Visible, Active           bool
	Dark, Nonclient, ColorRef int
	Left, Top, Width, Height  int
}

type frameReading struct {
	Method, Capture, System             string
	HWND                                uint64
	DPI                                 int
	Composition, ThemeActive, AppThemed bool
	SystemDark                          bool
	DarkAttr                            int

	CompositionHr, Flush int
	Samples              []captionSample
}

type captionPixels struct {
	Background                      color.NRGBA
	Text, Minimize, Maximize, Close int
}

func uiCaptionPixels(img image.Image, dpi int, dark bool) (captionPixels, error) {
	var result captionPixels
	b := img.Bounds()
	if dpi < 96 || dpi > 768 || b.Dx() < dpi*4 || b.Dy() < dpi {
		return result, fmt.Errorf("invalid frame dimensions %v at DPI %d", b, dpi)
	}
	px := func(dip int) int { return int(math.Round(float64(dip*dpi) / 96)) }
	bg, err := dominantPixel(img, image.Rect(b.Dx()/3, 6, b.Dx()*2/3, 23))
	if err != nil {
		return result, err
	}
	result.Background = bg
	if dark && PixelContrast(color.Black, bg) >= 3 || !dark && PixelContrast(color.White, bg) >= 3 {
		return result, fmt.Errorf("caption pixels do not match theme: %v", bg)
	}
	// Avoid the app icon and the top resize border. Count ink in the text
	// and each of the three system buttons independently. A solid strip or
	// a stale, opaque text backplate must not qualify as readable glyphs.
	ink := func(x0, x1 int, minimum float64) int {
		r := image.Rect(x0, px(4), x1, px(26)).Intersect(b)
		count := 0
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				if PixelContrast(img.At(x, y), bg) >= minimum {
					count++
				}
			}
		}
		if count*4 >= r.Dx()*r.Dy() {
			return 0
		}
		return count
	}
	result.Text = ink(px(27), px(128), 4.5)
	for i, dst := range []*int{&result.Close, &result.Maximize, &result.Minimize} {
		middle := b.Max.X - px(23+46*i)
		*dst = ink(middle-px(15), middle+px(15), 3)
	}
	if result.Text < px(12) || min(result.Close, result.Maximize, result.Minimize) < px(3) {
		return result, fmt.Errorf("unreadable caption or missing system button: %+v", result)
	}
	return result, nil
}

func uiInspectFrame(s *Session, filename, tag, mode string) (frameReading, error) {
	var reading frameReading
	dest := filepath.Join(s.Case.Out, filename+".png")
	raw, err := s.WindowAction("capture-frame", "-OutPath", dest)
	if err != nil {
		return reading, err
	}
	if err = json.Unmarshal(raw, &reading); err != nil {
		return reading, fmt.Errorf("frame capture %s: %w", tag, err)
	}
	c := s.Case
	c.Record("frame_trace_"+tag, reading)
	c.Record("window_capture_method_"+tag, reading.Method)
	if reading.Method != "desktop" || reading.Capture != "CopyFromScreen" || reading.HWND == 0 || !reading.Composition || reading.Flush != 0 || len(reading.Samples) < 6 {
		return reading, fmt.Errorf("incomplete desktop capture %s: %+v", tag, reading)
	}
	last := reading.Samples[len(reading.Samples)-1]
	if !last.Visible || !last.Active || last.Phase != "captured" || last.Nonclient != 1 || last.ColorRef < 0 || last.Dark < 0 || (last.Dark != 0) != (mode == "dark") {
		return reading, fmt.Errorf("unexpected final DWM state for %s: %+v", tag, last)
	}
	f, err := os.Open(dest)
	if err != nil {
		return reading, err
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return reading, err
	}
	if b := img.Bounds(); b.Dx() != last.Width || b.Dy() != last.Height {
		return reading, fmt.Errorf("frame moved during %s capture: %v, %+v", tag, b, last)
	}
	pixels, err := uiCaptionPixels(img, reading.DPI, mode == "dark")
	c.Record("caption_rgb_"+tag, pixels.Background)
	c.Record("caption_ink_"+tag, pixels)
	if err != nil {
		return reading, fmt.Errorf("%s: %w", tag, err)
	}
	if px := pixels.Background; !uiSameColor(px, color.NRGBA{R: uint8(last.ColorRef), G: uint8(last.ColorRef >> 8), B: uint8(last.ColorRef >> 16), A: 255}, 3) {
		return reading, fmt.Errorf("desktop sample and captured title diverged at %s: %v and %#x", tag, px, last.ColorRef)
	}
	return reading, nil
}

func uiVisualSequence(s *Session) error {
	system, err := uiReadFrameTheme(s)
	if err != nil {
		return err
	}
	s.Case.Record("initial_system_theme", system)
	var hwnd uint64
	for _, step := range []struct{ tag, source, mode string }{
		{"first-show", "", system}, {"select-light", "Light", "light"}, {"select-dark", "Dark", "dark"}, {"back-light", "Light", "light"}, {"follow", "System", system},
	} {
		s.Case.Record("theme_request_"+step.tag, map[string]any{"at": time.Now().UTC(), "source": step.source, "expected": step.mode})
		if step.source != "" {
			if err := s.Press(step.source); err != nil {
				return err
			}
			if _, err := uiWaitNode(s, "selected "+step.source+" appearance", func(n Node) bool {
				return n.Role == "radio" && n.Label == step.source && slices.Contains(n.States, "checked")
			}); err != nil {
				return err
			}
		}
		// Capture the client and system-composited title independently.
		client, err := uiCapturePNG(s, "client-"+step.tag+".png")
		if err != nil {
			return err
		}
		b := client.Bounds()
		bg, err := dominantPixel(client, image.Rect(b.Dx()/3, 6, b.Dx()*2/3, 23))
		if err != nil {
			return err
		}
		s.Case.Record("client_rgb_"+step.tag, bg)
		frame, err := uiInspectFrame(s, "frame-"+step.tag, step.tag, step.mode)
		if err != nil {
			return err
		}
		if (step.source == "" || step.source == "System") && frame.SystemDark != (step.mode == "dark") {
			return fmt.Errorf("%s: frame theme %s differs from system app preference", step.tag, step.mode)
		}

		if hwnd != 0 && frame.HWND != hwnd {
			return fmt.Errorf("owned HWND changed at %s", step.tag)
		}
		hwnd = frame.HWND
		if (step.mode == "dark" && PixelContrast(color.Black, bg) >= 3) || (step.mode == "light" && PixelContrast(color.White, bg) >= 3) {
			return fmt.Errorf("client appearance mismatch at %s: %v", step.tag, bg)
		}
	}
	s.Case.check("frame_theme_transitions", true, "Verified the same window on first show, light, dark, light and system using independent client and desktop pixels.")
	return nil
}
