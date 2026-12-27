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
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func uiSystem(c *Case) error {
	if err := c.Subcase("preconsent-canvas", uiFirstCanvas); err != nil {
		return err
	}
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	if err := uiSeedCharts(c); err != nil {
		return err
	}
	s, err := c.Start(map[string]string{
		"TOKENSCOPE_ACCEPTANCE_TEST_CASE": "chart-transition",
		"HTTPS_PROXY":                     "http://127.0.0.1:1",
		"HTTP_PROXY":                      "http://127.0.0.1:2",
	})
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 6, 12*time.Second); err != nil {
		return err
	}
	initialFrame, err := uiReadFrameTheme(s)
	if err != nil {
		return err
	}
	base, err := uiDPIProbe(s, "native-os-dpi", 1)
	if err != nil {
		return err
	}
	for _, choice := range []struct {
		label string
		theme string
		solid color.NRGBA
	}{
		{"Light", "light", color.NRGBA{255, 255, 255, 255}},
		{"Dark", "dark", color.NRGBA{44, 44, 46, 255}},
	} {
		if err = uiSetFrameTheme(s, choice.label, choice.theme); err != nil {
			return err
		}
		if err = uiDateColors(s, choice.theme, choice.solid); err != nil {
			return err
		}
	}
	c.Prove("date_outer_surface_matches_contract", "原生绘制的日期弹层在浅深两种 DWM 框架主题均实测到单层实色，浅色 #FFFFFF、深色 #2C2C2E。")
	c.Prove("ui_control_material", "同一原生日期弹层的 Cancel 按钮同时对实际 PNG 的轮廓和文字取样，浅深两种主题均达到 3:1 与 4.5:1。")
	if err = uiSetFrameTheme(s, "System", initialFrame); err != nil {
		return err
	}
	c.Record("system_native_frame_theme", initialFrame)
	if err := uiColdSegment(s, initialFrame); err != nil {
		return err
	}
	if err = uiDateKeys(s); err != nil {
		return err
	}
	if err = uiDashboardResizing(s); err != nil {
		return err
	}
	if err := uiUseCharts(s, initialFrame); err != nil {
		return err
	}
	if readMotion, err := uiSystemReducedMotion(); err == nil {
		c.Record("windows_reduce_motion", readMotion)
	} else {
		c.Record("windows_reduce_motion_error", err.Error())
	}
	if err = uiHeadlessZoomAndMotion(c, 1); err != nil {
		return err
	}
	c.Prove("reduced_motion_preserves_controls_and_layout", "实窗检查键盘操作和筛选布局并记录宿主偏好；同套分段控件在独立 ui.NewTesterWith 中显式启用 ReduceMotion，选择仍更新且外框不移动。")
	if err = uiSetFrameTheme(s, "Dark", "dark"); err != nil {
		return err
	}
	if err = uiSettingsSection(s, "About"); err != nil {
		return err
	}
	if err = uiVerifyAbout(s, false); err != nil {
		return err
	}
	if err = s.Press("General"); err != nil {
		return err
	}
	if err = uiSelect(s, "Language", "简体中文"); err != nil {
		return err
	}
	if _, err = s.Wait("界面语言"); err != nil {
		return err
	}
	if err = s.Press("代理"); err != nil {
		return err
	}
	for _, label := range []string{"跟随系统", "直连", "手动指定", "检测到环境变量 HTTPS_PROXY, HTTP_PROXY"} {
		if _, err = s.Wait(label); err != nil {
			return err
		}
	}
	if err = uiVisualSettle(c); err != nil {
		return err
	}
	if err = s.Capture("proxy-zh-dark"); err != nil {
		return err
	}
	if err = s.Press("关于"); err != nil {
		return err
	}
	if err = uiVerifyAbout(s, true); err != nil {
		return err
	}
	desired, err := uiResize(s, 1150, 690)
	if err != nil {
		return err
	}
	if err = uiClose(s); err != nil {
		return err
	}
	s, err = c.Start()
	if err != nil {
		return err
	}
	if _, err = s.Wait("汇总"); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 9*time.Second, "restored title-bar theme and window client size", func() (bool, error) {
		actual, err := uiGeometryOf(s)
		if err != nil {
			return false, err
		}
		f, err := uiReadFrameTheme(s)
		return f == "dark" && math.Abs(float64(actual.Width-desired.Width)) <= 3 &&
			math.Abs(float64(actual.Height-desired.Height)) <= 3, err
	}); err != nil {
		return err
	}
	if err = s.Capture("system-restored-zh-dark.png"); err != nil {
		return err
	}
	if err = uiClose(s); err != nil {
		return err
	}
	c.Record("restored_physical_client", desired)
	c.Prove("settings_about_contract", "原生英语设置与实时切换的简中设置都显示同一运行版本与两个可打开的离线法律正文，重启后保留简中和原生深色标题栏。")

	for _, zoom := range []struct {
		env, name string
		value     float64
	}{{"1.5", "zoom-150", 1.5}, {"2.0", "zoom-200", 2}} {
		if err = c.Subcase(zoom.name, func(sc *Case) error {
			if err := uiSeed(sc, nil); err != nil {
				return err
			}
			z, err := sc.Start(map[string]string{"TOKENSCOPE_ACCEPTANCE_ZOOM": zoom.env})
			if err != nil {
				return err
			}
			probe, err := uiDPIProbe(z, zoom.name, zoom.value)
			if err != nil {
				return err
			}
			sc.Record("separate_reference_unzoomed_os_dpi", base)
			sc.Record("physical_nav_height_ratio", probe.NavPixels/base.NavPixels)
			if err = uiHeadlessZoomAndMotion(sc, zoom.value); err != nil {
				return err
			}
			return uiClose(z)
		}); err != nil {
			return err
		}
	}
	return nil
}

func uiFirstCanvas(c *Case) error {
	s, err := c.Start()
	if err != nil {
		return err
	}
	img, err := uiCapturePNG(s, "preconsent-first-observed.png")
	if err != nil {
		return err
	}
	if _, err = s.Wait(fmt.Sprintf("Read and accept both revision %d legal documents to continue.", settings.PrivacyPolicyRevision)); err != nil {
		return err
	}
	frame, err := uiReadFrameTheme(s)
	if err != nil {
		return err
	}
	p := theme.Palette(frame == "dark").Canvas
	expected := color.NRGBA{p.R, p.G, p.B, 255}
	b := img.Bounds()
	canvas, err := dominantPixel(img, image.Rect(b.Min.X+2, b.Max.Y-5, b.Min.X+6, b.Max.Y-2))
	if err != nil || !uiSameColor(canvas, expected, 3) {
		return fmt.Errorf("first observed pre-consent canvas %v differs from frame %s palette %v: %v", canvas, frame, expected, err)
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	if _, ok := uiNamedRole(nodes, "Settings", "radio"); ok {
		return fmt.Errorf("first pre-consent capture unexpectedly exposed business navigation")
	}
	c.Record("preconsent_frame_theme", frame)
	c.Record("first_observed_canvas_rgba", canvas)
	c.Prove("prepaint_theme_has_correct_canvas", "实窗接通后首张未同意 PNG 的画布角落与 DWM 标题栏浅深模式一致，无白色回退。补充 ui.NewTesterWith 对两种主题真正首帧的精确像素断言。")
	if err = s.Close(); err != nil {
		return err
	}
	if err = s.Press("Exit"); err != nil {
		return err
	}
	return s.Exit()
}

func uiCapturePNG(s *Session, name string) (image.Image, error) {
	if err := s.Capture(name); err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(s.Case.Out, name))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return png.Decode(f)
}

func uiReadFrameTheme(s *Session) (string, error) {
	raw, err := s.WindowAction("theme")
	if err != nil {
		return "", err
	}
	theme, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "FRAME_THEME ")
	if !ok || (theme != "light" && theme != "dark") {
		return "", fmt.Errorf("unknown DWM theme %q", raw)
	}
	return theme, nil
}

func uiSetFrameTheme(s *Session, caption, expected string) error {
	if err := s.Press(caption); err != nil {
		return err
	}
	return uiEventually(s.Case.Ctx, 10*time.Second, "DWM frame theme is "+expected, func() (bool, error) {
		value, err := uiReadFrameTheme(s)
		return value == expected, err
	})
}

func uiGeometryOf(s *Session) (uiGeometry, error) {
	raw, err := s.WindowAction("geometry")
	if err != nil {
		return uiGeometry{}, err
	}
	return uiDecodeGeometry(raw)
}

func uiResize(s *Session, w, h int) (uiGeometry, error) {
	old, err := uiGeometryOf(s)
	if err != nil {
		return uiGeometry{}, err
	}
	// The minimum size is in DIPs. Request physical pixels appropriate
	// for the real monitor, not an emulated DPI or SetZoom factor.
	d := float64(old.DPI) / 96
	width := int(math.Round(float64(w) * d))
	height := int(math.Round(float64(h) * d))
	if _, err = s.WindowAction("resize", "-Width", strconv.Itoa(width), "-Height", strconv.Itoa(height)); err != nil {
		return uiGeometry{}, err
	}
	var actual uiGeometry
	err = uiEventually(s.Case.Ctx, 8*time.Second, "native client reaches requested pixel size", func() (bool, error) {
		var err error
		actual, err = uiGeometryOf(s)
		return math.Abs(float64(actual.Width-width)) <= 2 && math.Abs(float64(actual.Height-height)) <= 2, err
	})
	if err != nil {
		return actual, fmt.Errorf("%w (wanted %d×%d px, got %+v)", err, width, height, actual)
	}
	return actual, nil
}

type uiDPIObservation struct {
	OSDPI                               int
	OSClientPixels, CapturedPixels      [2]int
	OSWindowDIPs                        [2]float64
	PixelsPerOSWindowDIP                [2]float64
	RequestedZoom, NavPixels            float64
	MeasuredZoom, EffectiveContentScale float64
}

func uiDPIProbe(s *Session, name string, requested float64) (uiDPIObservation, error) {
	var out uiDPIObservation
	n, err := uiWaitNode(s, "visible native summary navigation", func(n Node) bool {
		return n.Role == "radio" && n.Label == "Summary"
	})
	if err != nil {
		return out, err
	}
	geom, err := uiResize(s, 980, 620)
	if err != nil {
		return out, err
	}
	dpiRaw, err := s.WindowAction("dpi")
	if err != nil {
		return out, err
	}
	var pid, dpi int
	if _, err = fmt.Sscanf(string(dpiRaw), "PID %d DPI %d", &pid, &dpi); err != nil || pid != s.PID || geom.DPI != dpi {
		return out, fmt.Errorf("inconsistent GetDpiForWindow evidence %q vs %+v: %v", dpiRaw, geom, err)
	}
	win, err := uiWindow(s)
	if err != nil {
		return out, err
	}
	img, err := uiCapturePNG(s, name+".png")
	if err != nil {
		return out, err
	}
	b := img.Bounds()
	sx, sy := float64(b.Dx())/win.ContentBounds.Width, float64(b.Dy())/win.ContentBounds.Height
	zoom := n.Bounds.Height / components.SegmentedHitSize
	scale := float64(dpi) / 96
	if math.Abs(float64(b.Dx()-geom.Width)) > 2 || math.Abs(float64(b.Dy()-geom.Height)) > 2 ||
		math.Abs(sx-scale) > .03 || math.Abs(sy-scale) > .03 || math.Abs(zoom-requested) > .04 {
		return out, fmt.Errorf("native DPI/zoom inconsistency: pct=%g measured=%g DPI=%d PNG=%v OS client=%+v logical=%+v segment=%+v",
			requested, zoom, dpi, b, geom, win.ContentBounds, n.Bounds)
	}
	out = uiDPIObservation{OSDPI: dpi, OSClientPixels: [2]int{geom.Width, geom.Height}, CapturedPixels: [2]int{b.Dx(), b.Dy()},
		OSWindowDIPs: [2]float64{win.ContentBounds.Width, win.ContentBounds.Height}, PixelsPerOSWindowDIP: [2]float64{sx, sy},
		RequestedZoom: requested, MeasuredZoom: zoom, NavPixels: n.Bounds.Height * sy, EffectiveContentScale: sy * zoom}
	s.Case.Record("dpi_and_native_zoom", out)
	return out, nil
}

func uiSameColor(a, b color.NRGBA, tolerance float64) bool {
	return math.Abs(float64(a.R)-float64(b.R)) <= tolerance && math.Abs(float64(a.G)-float64(b.G)) <= tolerance &&
		math.Abs(float64(a.B)-float64(b.B)) <= tolerance && a.A == b.A
}

func uiControlContrast(img image.Image, r image.Rectangle) (float64, float64, error) {
	if r.Dx() < 26 || r.Dy() < 16 {
		return 0, 0, fmt.Errorf("control is too small to sample separately: %v", r)
	}
	y := (r.Min.Y + r.Max.Y) / 2
	background, err := dominantPixel(img, image.Rect(r.Min.X+7, y-3, r.Min.X+11, y+4))
	if err != nil {
		return 0, 0, err
	}
	outside, err := dominantPixel(img, image.Rect(r.Min.X-8, y-3, r.Min.X-4, y+4))
	if err != nil {
		return 0, 0, err
	}
	var stroke float64
	for x := r.Min.X - 1; x <= r.Min.X+4; x++ {
		pixel, err := dominantPixel(img, image.Rect(x, y-5, x+1, y+6))
		if err != nil {
			return 0, 0, err
		}
		stroke = max(stroke, PixelContrast(pixel, outside))
	}
	var glyph []float64
	for row := y - r.Dy()/3; row < y+r.Dy()/3; row++ {
		for x := r.Min.X + r.Dx()/5; x < r.Max.X-r.Dx()/5; x++ {
			glyph = append(glyph, PixelContrast(img.At(x, row), background))
		}
	}
	slices.Sort(glyph)
	// Require several matching high-contrast pixels, not one asterisk,
	// antialiasing spike or JPEG-like artifact at one sample.
	return stroke, glyph[len(glyph)-6], nil
}

func uiDateColors(s *Session, mode string, expected color.NRGBA) error {
	if err := s.Press("All time"); err != nil {
		return err
	}
	panel, err := s.Wait("Date range")
	if err != nil {
		return err
	}
	cancel, err := uiWaitNode(s, "calendar Cancel button", func(n Node) bool {
		return n.Role == "button" && n.Label == "Cancel" && n.Supports("press")
	})
	if err != nil {
		return err
	}
	img, err := uiCapturePNG(s, "date-surface-"+mode+".png")
	if err != nil {
		return err
	}
	win, err := uiWindow(s)
	if err != nil {
		return err
	}
	// MyGo accessibility bounds are client-relative. ContentBounds' origin
	// is in desktop space and must not offset the native client snapshot.
	content := Rect{Width: win.ContentBounds.Width, Height: win.ContentBounds.Height}
	ps := uiPixelRect(panel.Bounds, content, img.Bounds())
	colorBox := image.Rect(ps.Min.X+9, ps.Min.Y+10, ps.Min.X+12, ps.Min.Y+15)
	actual, err := dominantPixel(img, colorBox)
	if err != nil || !uiSameColor(actual, expected, 3) {
		return fmt.Errorf("%s date outer surface pixel %v, expected %v at %v: %v", mode, actual, expected, colorBox, err)
	}
	button := uiPixelRect(cancel.Bounds, content, img.Bounds())
	stroke, text, err := uiControlContrast(img, button)
	if err != nil || stroke < 3 || text < 4.5 {
		return fmt.Errorf("%s native Cancel outline %.2f:1/text %.2f:1 (need 3:1 and 4.5:1) in %v: %v", mode, stroke, text, button, err)
	}
	s.Case.Record("date_real_pixels_"+mode, map[string]any{"rgba": actual, "outline_contrast": stroke, "text_contrast": text})
	if err = s.Key("Escape"); err != nil {
		return err
	}
	return s.WaitGone("Date range")
}

func uiDateKeys(s *Session) error {
	c := s.Case
	before, err := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
	if err != nil {
		return err
	}
	if err = s.Action("All time", "focus", nil); err != nil {
		return err
	}
	if err = s.Key("Enter"); err != nil {
		return err
	}
	for _, field := range []struct{ name, placeholder string }{
		{"Start date", "yyyy-MM-dd"}, {"Start time", "HH:mm"}, {"End date", "yyyy-MM-dd"}, {"End time", "HH:mm"},
	} {
		if _, err = uiWaitNode(s, field.name+" editable field", func(n Node) bool {
			return n.Role == "textField" && n.Label == field.name && n.Placeholder == field.placeholder && n.Supports("focus")
		}); err != nil {
			return err
		}
	}
	textInput := func(label, value string) error {
		if err := s.Action(label, "focus", nil); err != nil {
			return err
		}
		return s.Client.Input(c.Ctx, s.Window, InputEvent{Type: "key", Key: "Ctrl+A"}, InputEvent{Type: "text", Text: value})
	}
	if err = textInput("Start date", time.Now().UTC().Format(time.DateOnly)); err != nil {
		return err
	}
	if err = textInput("Start time", "25:00"); err != nil {
		return err
	}
	if err = s.Action("Apply", "focus", nil); err != nil {
		return err
	}
	if err = s.Key("Enter"); err != nil {
		return err
	}
	if _, err = s.Wait("Enter a valid time in 24-hour HH:mm format."); err != nil {
		return err
	}
	if err = s.Key("Escape"); err != nil {
		return err
	}
	if err = s.WaitGone("Date range"); err != nil {
		return err
	}
	err = uiEventually(c.Ctx, 4*time.Second, "keyboard focus restored to date trigger", func() (bool, error) {
		tree, err := s.Client.Tree(c.Ctx, s.Window)
		if err != nil {
			return false, err
		}
		n, ok := uiNamedRole(tree.Nodes, "All time", "button")
		return ok && tree.Focus == n.ID && n.Description == "All time", nil
	})
	if err != nil {
		return err
	}
	after, err := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
	if err != nil || !reflect.DeepEqual(before.UI.ViewFilters, after.UI.ViewFilters) {
		return fmt.Errorf("invalid/Escape keyboard draft changed saved date filter: %v", err)
	}
	c.Prove("ui_date_keyboard_matrix", "用原生焦点与 Enter 打开四个具 yyyy-MM-dd / HH:mm 语义的字段，实际键入 25:00 并键盘提交产生错误。Escape 后焦点回到日期键，未改写筛选。")
	return nil
}

func uiHeadlessZoomAndMotion(c *Case, zoom float64) error {
	selected := 0
	t := ui.NewTesterWith(func(v *ui.Context) {
		components.Segmented(v, theme.Palette(false), components.SegmentedOptions{
			Label: "Test segments", Selected: &selected, Items: []components.Segment{{Label: "First"}, {Label: "Second"}},
		})
	}, 580, 310, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
	t.SetZoom(float32(zoom))
	a, ok := t.Find("Second")
	if !ok || a.H <= 0 || a.W <= 0 {
		return fmt.Errorf("headless native SetZoom %g lost second option geometry", zoom)
	}
	t.ClickAt(a.X+a.W/2, a.Y+a.H/2)
	b, ok := t.Find("Second")
	if !ok || b != a || selected != 1 {
		return fmt.Errorf("reduced-motion native radio changed layout or failed to select: %v → %v selected=%d", a, b, selected)
	}
	c.Record("headless_reduced_motion_layout", map[string]any{"zoom": zoom, "segment_bounds": b})
	return nil
}

// Verify both responsive widths, then scroll the real scroll container and
// restore the retained route. These bounds come from the native access tree.
func uiDashboardResizing(s *Session) error {
	c := s.Case
	for _, size := range [][2]int{{1280, 820}, {980, 620}} {
		if _, err := uiResize(s, size[0], size[1]); err != nil {
			return err
		}
		nodes, err := s.Tree()
		if err != nil {
			return err
		}
		win, err := uiWindow(s)
		if err != nil {
			return err
		}
		apps := append([]string{"All apps"}, uiAppLabels[:]...)
		appY := -1.0
		prevX := -1.0
		for _, label := range apps {
			n, ok := uiNamedRole(nodes, label, "radio")
			if label == uiLegacyIDEName {
				if ok {
					return fmt.Errorf("default-disabled IDE visible at %d×%d", size[0], size[1])
				}
				continue
			}
			if !ok || n.Bounds.X <= prevX || (appY >= 0 && math.Abs(n.Bounds.Y-appY) > 1) ||
				n.Bounds.X+n.Bounds.Width > win.ContentBounds.Width {
				return fmt.Errorf("%d×%d icon strip wraps or clips at %s: %+v", size[0], size[1], label, n.Bounds)
			}
			appY, prevX = n.Bounds.Y, n.Bounds.X
		}
		date, ok := uiNamedRole(nodes, "All time", "button")
		if !ok || date.Bounds.Y <= appY+15 {
			return fmt.Errorf("%d×%d date trigger is not on independent filter row", size[0], size[1])
		}
		for _, label := range []string{"By day", "By model", "By project", "By app"} {
			n, ok := uiNamedRole(nodes, label, "radio")
			if !ok || math.Abs(n.Bounds.Y-date.Bounds.Y) > 3 || n.Bounds.X <= date.Bounds.X {
				return fmt.Errorf("%d×%d dimension %s not on second filter row: %+v", size[0], size[1], label, n.Bounds)
			}
		}
		if err := s.Capture(fmt.Sprintf("layout-%dx%d.png", size[0], size[1])); err != nil {
			return err
		}
	}
	c.Prove("ui_adjustment_shapes", "在原生 980×620 与 1280×820 DIP 窗口测到「全部＋十一个默认启用的应用」等高单行无溢出；日期与四维度位于独立的第二行。")

	window, err := uiWindow(s)
	if err != nil {
		return err
	}
	readNavigation := func() (Node, error) {
		return uiWaitNode(s, "fixed Summary navigation", func(n Node) bool { return n.Role == "radio" && n.Label == "Summary" })
	}
	initialNav, err := readNavigation()
	if err != nil {
		return err
	}
	heading, err := uiWaitNode(s, "scrolling summary heading", func(n Node) bool { return n.Label == "Usage summary" && n.Role == "heading" })
	if err != nil {
		return err
	}
	x, y := window.ContentBounds.Width*.80, window.ContentBounds.Height*.72
	if err = s.Scroll(x, y, 0, 570); err != nil {
		return err
	}
	var scrollPosition float64
	err = uiEventually(c.Ctx, 5*time.Second, "real summary scroll moves body", func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		for _, n := range nodes {
			if n.Label == heading.Label && n.Role == heading.Role {
				scrollPosition = n.Bounds.Y
				return scrollPosition < heading.Bounds.Y-28, nil
			}
		}
		scrollPosition = -1
		return true, nil // inaccessible when fully clipped
	})
	if err != nil {
		return err
	}
	scrolledNav, err := readNavigation()
	if err != nil {
		return err
	}
	if math.Abs(initialNav.Bounds.Y-scrolledNav.Bounds.Y) > 1 {
		return fmt.Errorf("page body scroll moved the navigation: %+v → %+v", initialNav.Bounds, scrolledNav.Bounds)
	}
	if err = uiSettingsSection(s, "General"); err != nil {
		return err
	}
	if err = s.Press("Summary"); err != nil {
		return err
	}
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	if n, ok := uiNamedRole(nodes, heading.Label, heading.Role); ok && n.Bounds.Y >= heading.Bounds.Y-2 {
		return fmt.Errorf("returning from Settings discarded real summary scroll anchor")
	}
	if err = s.Capture("summary-scroll-retained.png"); err != nil {
		return err
	}
	c.Record("body_and_fixed_navigation_before_after", map[string]any{"body_before": heading.Bounds.Y,
		"body_after": scrollPosition, "nav_before": initialNav.Bounds.Y, "nav_after": scrolledNav.Bounds.Y})
	c.Prove("real_app_scroll_keeps_navigation_visible", "窗口实际收到滚轮后内容向上滚动，顶部导航不移动；从设置页回到汇总页仍保留滚动锚点。")
	if err = s.Scroll(x, y, 0, -940); err != nil {
		return err
	}
	_, err = uiWaitNode(s, "summary returned to top", func(n Node) bool {
		return n.Label == heading.Label && n.Bounds.Y >= heading.Bounds.Y-3
	})
	return err
}

func uiVerifyAbout(s *Session, chinese bool) error {
	c := s.Case
	versionLabel, policy, terms, closeLabel, suffix := "Running version", "Privacy Policy", "License Agreement", "Close", "en"
	if chinese {
		versionLabel, policy, terms, closeLabel, suffix = "运行版本", "隐私政策", "用户许可协议", "关闭", "zh"
	}
	if _, err := s.Wait(versionLabel); err != nil {
		return err
	}
	n, err := uiWaitNode(s, "runtime semantic version", func(n Node) bool {
		p := strings.Split(strings.TrimPrefix(n.Label, "v"), ".")
		if len(p) != 3 || n.Role != "text" {
			return false
		}
		for _, item := range p {
			if _, err := strconv.ParseUint(item, 10, 32); err != nil {
				return false
			}
		}
		return true
	})
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(c.Repo, "mygo.json"))
	if err != nil {
		return err
	}
	var release struct{ Version string }
	if err = json.Unmarshal(raw, &release); err != nil || n.Label != release.Version {
		return fmt.Errorf("About runtime version %q differs from desktop build version %q: %v", n.Label, release.Version, err)
	}
	c.Record("about_runtime_version_"+suffix, n.Label)
	revision := fmt.Sprintf("共同同意修订号：%d）", settings.PrivacyPolicyRevision)
	for _, entry := range []struct{ label, file string }{{policy, "policy"}, {terms, "terms"}} {
		if err = s.Press(entry.label); err != nil {
			return err
		}
		if _, err = uiWaitNode(s, "embedded "+entry.file+" "+revision, func(n Node) bool {
			return strings.Contains(n.Label, revision)
		}); err != nil {
			return err
		}
		if !chinese {
			if _, err = s.Wait("The Simplified Chinese legal text is authoritative."); err != nil {
				return err
			}
		}
		if err = s.Capture("about-" + suffix + "-" + entry.file + ".png"); err != nil {
			return err
		}
		if err = s.Press(closeLabel); err != nil {
			return err
		}
		if err = s.WaitGone(closeLabel); err != nil {
			return err
		}
	}
	return nil
}
