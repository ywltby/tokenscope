package windowstate

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestRestorableOnAnyMonitor(t *testing.T) {
	primary := Rect{Width: 1920, Height: 1080}
	left := Rect{X: -1200, Width: 1200, Height: 900}
	for _, tc := range []struct {
		name     string
		state    State
		monitors []Rect
		want     bool
	}{
		{"inside", State{X: 100, Y: 50, Width: 1280, Height: 820}, []Rect{primary}, true},
		{"partial", State{X: 1800, Y: 100, Width: 1280, Height: 820}, []Rect{primary}, true},
		{"edge only", State{X: 1920, Y: 100, Width: 400, Height: 300}, []Rect{primary}, false},
		{"unplugged monitor", State{X: -1100, Y: 50, Width: 400, Height: 300}, []Rect{primary}, false},
		{"left monitor", State{X: -1100, Y: 50, Width: 400, Height: 300}, []Rect{primary, left}, true},
		{"no enumeration", State{X: 3000, Y: 100, Width: 400, Height: 300}, nil, true},
		{"maximized uses OS placement", State{X: 3000, Y: 100, Width: 400, Height: 300, Maximized: true}, []Rect{primary}, true},
		{"negative width", State{X: 100, Y: 50, Width: -1, Height: 300}, []Rect{primary}, false},
		{"nonfinite position", State{X: math.Inf(1), Y: 50, Width: 400, Height: 300}, []Rect{primary}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RestorableOnAnyMonitor(tc.state, tc.monitors); got != tc.want {
				t.Fatalf("restorable = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRestorableSaturatesHugeCoordinatesWithoutWrapping(t *testing.T) {
	monitors := []Rect{{Width: 1920, Height: 1080}}
	overlap := State{X: 100, Y: 100, Width: 1e300, Height: 300}
	if !RestorableOnAnyMonitor(overlap, monitors) {
		t.Fatal("huge width lost its intersection with the primary monitor")
	}
	for _, state := range []State{
		{X: 1e300, Y: 1e300, Width: 1e300, Height: 1e300},
		{X: -1e300, Y: -1e300, Width: 1e300, Height: 1e300},
	} {
		if RestorableOnAnyMonitor(state, monitors) {
			t.Fatalf("huge off-screen rectangle was considered visible: %+v", state)
		}
	}
}

func TestWindowStateReadsAndWritesLegacyJSONShape(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "window-state.json")
	if got, err := Load(path); err != nil || got != nil {
		t.Fatalf("missing snapshot = %v, %v", got, err)
	}
	legacy := []byte("{\n  \"width\": 1260.0,\n  \"height\": 800.0,\n  \"x\": -133.0,\n  \"y\": 43.0,\n  \"maximized\": true\n}")
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	want := State{X: -133, Y: 43, Width: 1260, Height: 800, Maximized: true}
	if got, err := Load(path); err != nil || got == nil || *got != want {
		t.Fatalf("legacy snapshot = %v, %v, want %+v", got, err, want)
	}
	body, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(body, legacy) {
		t.Fatalf("load changed legacy snapshot: %q, %v", body, err)
	}
	want.Maximized = false
	want.Width = 1280
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(path); err != nil || got == nil || *got != want {
		t.Fatalf("saved snapshot = %v, %v, want %+v", got, err, want)
	}
	body, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || len(fields) != 5 {
		t.Fatalf("expected legacy five-field JSON, got %q, %v", body, err)
	}
	for _, key := range []string{"width", "height", "x", "y", "maximized"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("legacy field %q missing in %s", key, body)
		}
	}
}

func TestWindowStateRejectsCorruptAndIncompleteSnapshots(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for name, body := range map[string]string{
		"invalid":            "{",
		"missing-coordinate": `{"width": 1200, "height": 800, "y": 20, "maximized": false}`,
		"missing-flag":       `{"width": 1200, "height": 800, "x": 10, "y": 20}`,
		"null-coordinate":    `{"width": 1200, "height": 800, "x": null, "y": 20, "maximized": false}`,
		"empty-size":         `{"width": 0, "height": 800, "x": 10, "y": 20, "maximized": false}`,
		"trailing-data":      `{"width": 1200, "height": 800, "x": 10, "y": 20, "maximized": false} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(root, name+".json")
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := Load(path); err == nil || got != nil {
				t.Fatalf("corrupt snapshot accepted: %v, %v", got, err)
			}
			unchanged, err := os.ReadFile(path)
			if err != nil || string(unchanged) != body {
				t.Fatalf("bad snapshot was modified: %q, %v", unchanged, err)
			}
		})
	}
}

func TestBadSaveLeavesLastValidSnapshot(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "window-state.json")
	want := State{X: -200, Y: 18, Width: 1000, Height: 704}
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	bad := want
	bad.X = math.NaN()
	if err := Save(path, bad); err == nil {
		t.Fatal("bad geometry unexpectedly replaced the valid snapshot")
	}
	if got, err := Load(path); err != nil || got == nil || *got != want {
		t.Fatalf("last valid snapshot = %v, %v", got, err)
	}
}

func TestMinimizingAndMaximizingPreserveNormalPlacement(t *testing.T) {
	normal := State{X: -1200, Y: 130, Width: 1200, Height: 760}
	maxFrame := State{Width: 1912, Height: 1032}
	maximized, ok := selectCapture(&normal, maxFrame, false, true)
	want := normal
	want.Maximized = true
	if !ok || maximized != want || normal.Maximized {
		t.Fatalf("maximizing changed normal geometry: %+v, %v", maximized, ok)
	}

	minFrame := State{X: -32000, Y: -32000, Width: 160, Height: 28}
	if got, ok := selectCapture(&maximized, minFrame, true, false); !ok || got != want {
		t.Fatalf("minimizing dropped normal geometry or maximized flag: %+v, %v", got, ok)
	}
	if got, ok := selectCapture(nil, minFrame, true, false); ok {
		t.Fatalf("captured minimized sentinel as first geometry: %+v", got)
	}
	if got, ok := selectCapture(&maximized, normal, false, false); !ok || got != normal {
		t.Fatalf("returning to normal did not refresh state: %+v, %v", got, ok)
	}
}

func TestNativePlacementAddsFrameAndRejectsOverflow(t *testing.T) {
	state := State{X: -1200, Y: 100, Width: 1280, Height: 820}
	x, y, width, height, ok := nativePlacement(state, 16, 39)
	if !ok || x != -1200 || y != 100 || width != 1296 || height != 859 {
		t.Fatalf("wrong physical origin or frame adjustment: %d %d %d %d %v", x, y, width, height, ok)
	}
	for _, bad := range []State{
		{X: 100, Y: 100, Width: 1e300, Height: 400},
		{X: 1e300, Y: 100, Width: 1280, Height: 820},
		{X: math.MaxInt32 - 10, Y: 100, Width: 1280, Height: 820},
		{X: -1200, Y: 100, Width: math.MaxInt32, Height: 820},
	} {
		if _, _, _, _, ok := nativePlacement(bad, 16, 39); ok {
			t.Fatalf("unrepresentable placement was passed to native API: %+v", bad)
		}
	}
}
