package main

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestNativePreviewConstructsAccessibleTableAndControls(t *testing.T) {
	preview := ui.NewTester(nativePreview(), 980, 620)
	const title = "\u7528\u91cf\u6c47\u603b"
	heading, ok := preview.AccessByRole(ui.RoleHeading, title)
	if !ok || heading.Level != 1 || !preview.HasText(title) {
		t.Fatalf("native preview heading not rendered with level 1: %+v", heading)
	}
	if refresh, ok := preview.AccessByRole(ui.RoleButton, "\u5237\u65b0"); !ok || refresh.Bounds.W <= 0 {
		t.Fatalf("native preview refresh button not rendered: %+v", refresh)
	}
	for _, item := range preview.AccessAll() {
		if item.Role == ui.RoleTable && item.Bounds.W > 0 {
			return
		}
	}
	t.Fatal("native preview table not rendered")
}
