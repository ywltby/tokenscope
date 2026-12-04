// Package windowstate preserves TokenScope's window-state.json format.
package windowstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"

	"github.com/egoist/mygo"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
)

// State is compatible with the old desktop shell. X and Y are the outer
// window's origin, and Width and Height are the client area's dimensions.
// On Windows all four numbers are physical pixels.
type State struct {
	Width     float64 `json:"width"`
	Height    float64 `json:"height"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Maximized bool    `json:"maximized"`
}

// Rect is a monitor rectangle in the same coordinate space as State.
type Rect struct {
	X, Y, Width, Height float64
}

func (s State) rect() Rect {
	return Rect{X: s.X, Y: s.Y, Width: s.Width, Height: s.Height}
}

func (r Rect) valid() bool {
	for _, value := range [...]float64{r.X, r.Y, r.Width, r.Height} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return r.Width >= 1 && r.Height >= 1
}

// RestorableOnAnyMonitor requires a positive-area intersection, unless the
// OS places the maximized window or monitor enumeration is unavailable.
func RestorableOnAnyMonitor(state State, monitors []Rect) bool {
	if !state.rect().valid() {
		return false
	}
	if state.Maximized || len(monitors) == 0 {
		return true
	}
	// Match the old shell's saturating conversion to signed Win32 window
	// coordinates. Edges are evaluated in int64 to avoid wrapping.
	x, y := signedCoordinate(state.X), signedCoordinate(state.Y)
	right := x + int64(min(state.Width, math.MaxInt32))
	bottom := y + int64(min(state.Height, math.MaxInt32))
	for _, monitor := range monitors {
		if !monitor.valid() {
			continue
		}
		mx, my := signedCoordinate(monitor.X), signedCoordinate(monitor.Y)
		if x < mx+int64(min(monitor.Width, math.MaxUint32)) && right > mx &&
			y < my+int64(min(monitor.Height, math.MaxUint32)) && bottom > my {
			return true
		}
	}
	return false
}

func signedCoordinate(value float64) int64 {
	return int64(max(math.MinInt32, min(value, math.MaxInt32)))
}

// Load reads a snapshot without changing it. A missing file is the ordinary
// first-run case. Errors let the shell fall back to the initial placement.
func Load(path string) (*State, error) {
	if err := acceptance.RecordPath("window_state_read", path, nil); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取窗口状态 %q：%w", path, err)
	}
	var wire struct {
		Width     *float64 `json:"width"`
		Height    *float64 `json:"height"`
		X         *float64 `json:"x"`
		Y         *float64 `json:"y"`
		Maximized *bool    `json:"maximized"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("解析窗口状态 %q：%w", path, err)
	}
	if wire.Width == nil || wire.Height == nil || wire.X == nil || wire.Y == nil || wire.Maximized == nil {
		return nil, fmt.Errorf("窗口状态 %q 缺少字段", path)
	}
	s := State{Width: *wire.Width, Height: *wire.Height, X: *wire.X, Y: *wire.Y, Maximized: *wire.Maximized}
	if !s.rect().valid() {
		return nil, fmt.Errorf("窗口状态 %q 的位置或尺寸无效", path)
	}
	return &s, nil
}

// Save durably replaces the explicitly supplied, application-owned path.
func Save(path string, state State) error {
	if !state.rect().valid() {
		return errors.New("窗口位置或尺寸无效")
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("编码窗口状态：%w", err)
	}
	if err := acceptance.RecordPath("window_state_write", path, nil); err != nil {
		return err
	}
	if err := fsutil.AtomicWrite(path, append(raw, '\n')); err != nil {
		return fmt.Errorf("保存窗口状态 %q：%w", path, err)
	}
	return nil
}

// Capture takes a snapshot on the UI thread without performing file I/O.
func Capture(window *mygo.Window, previous *State) (State, bool) {
	if window == nil || window.IsDestroyed() {
		return State{}, false
	}
	minimized, maximized := window.IsMinimized(), window.IsMaximized()
	var current State
	if !minimized && (!maximized || previous == nil || !previous.rect().valid()) {
		current = platformState(window)
	}
	return selectCapture(previous, current, minimized, maximized)
}

func selectCapture(previous *State, current State, minimized, maximized bool) (State, bool) {
	if minimized {
		if previous == nil || !previous.rect().valid() {
			return State{}, false
		}
		return *previous, true
	}
	if maximized && previous != nil && previous.rect().valid() {
		current = *previous
	}
	current.Maximized = maximized
	return current, current.rect().valid()
}

// Restore applies a snapshot on the UI thread. A rejected snapshot leaves the
// initial placement alone.
func Restore(window *mygo.Window, state State) bool {
	if window == nil || window.IsDestroyed() || !state.rect().valid() {
		return false
	}
	if state.Maximized {
		window.Maximize()
		return true
	}
	if !RestorableOnAnyMonitor(state, platformMonitors()) {
		return false
	}
	return platformRestore(window, state)
}

// A bounded intersection test can accept an enormous rectangle. Never pass
// it on to a platform call as a saturated position or size.
func nativePlacement(s State, extraWidth, extraHeight int64) (x, y, width, height int32, ok bool) {
	if !s.rect().valid() || s.X < math.MinInt32 || s.X > math.MaxInt32 ||
		s.Y < math.MinInt32 || s.Y > math.MaxInt32 ||
		s.Width > math.MaxInt32 || s.Height > math.MaxInt32 ||
		extraWidth < 0 || extraWidth > math.MaxInt32 || extraHeight < 0 || extraHeight > math.MaxInt32 {
		return 0, 0, 0, 0, false
	}
	w := int64(s.Width) + extraWidth
	h := int64(s.Height) + extraHeight
	if w > math.MaxInt32 || h > math.MaxInt32 ||
		int64(s.X)+w > math.MaxInt32 || int64(s.Y)+h > math.MaxInt32 {
		return 0, 0, 0, 0, false
	}
	return int32(s.X), int32(s.Y), int32(w), int32(h), true
}
