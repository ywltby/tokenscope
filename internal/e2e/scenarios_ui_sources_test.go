package e2e

import (
	"path/filepath"
	"testing"
)

func TestAntigravityDefaultSourceRequiresEnabledSwitchAndExactEffectivePath(t *testing.T) {
	expected := filepath.Join("C:\\synthetic-acceptance", "sources", "antigravity-cli")
	enabled := Node{Label: "Antigravity CLI", Role: "switch", States: []string{"checked"}}
	for _, tc := range []struct {
		name   string
		toggle Node
		path   string
		valid  bool
	}{
		{"enabled default", enabled, expected, true},
		{"display slash spelling", enabled, filepath.ToSlash(expected), true},
		{"disabled source", Node{Label: "Antigravity CLI", Role: "switch"}, expected, false},
		{"saving control", Node{Label: "Antigravity CLI", Role: "switch", States: []string{"checked", "disabled"}}, expected, false},
		{"different source", Node{Label: "Claude Code", Role: "switch", States: []string{"checked"}}, expected, false},
		{"outside sandbox", enabled, "C:/different/sources/antigravity-cli", false},
		{"nested directory", enabled, filepath.Join(expected, "brain"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := uiValidateAntigravityDefault(tc.toggle, []Node{{Label: tc.path}}, expected)
			if (err == nil) != tc.valid {
				t.Fatalf("source evidence validity=%t, want %t: %v", err == nil, tc.valid, err)
			}
		})
	}
}
