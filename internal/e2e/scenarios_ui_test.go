package e2e

import (
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestUISelectionRequiresItsOwnSettingsWriteBeforeReadingDisk(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	c := &Case{Ctx: t.Context(), Root: root, Data: filepath.Join(root, "tokenscope")}
	trace := filepath.Join(root, "acceptance-trace.jsonl")
	before := Node{ID: "zone", Role: "popUpButton", Label: "Reporting time zone", Value: "UTC", Bounds: Rect{Width: 200, Height: 35}}
	target := before
	target.Value = "Asia/Shanghai"
	var events []byte
	appendWrite := func(path, origin string, seq int) {
		t.Helper()
		row, err := json.Marshal(map[string]any{"seq": seq, "event": "settings_write", "path": path, "origin": origin})
		if err != nil {
			t.Fatal(err)
		}
		events = append(append(events, row...), '\n')
		if err := os.WriteFile(trace, events, 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, shown Node, want bool) {
		t.Helper()
		ok, err := uiSelectionSaved(c, 1, before, target.Value, []Node{shown})
		if err != nil || ok != want {
			t.Errorf("%s: saved=%t want=%t err=%v", name, ok, want, err)
		}
	}
	appendWrite(uiSettingsPath(c), "settings_update", 1)
	check("optimistic value and previous interval receipt", target, false)
	appendWrite(filepath.Join(root, "other.toml"), "settings_update", 2)
	appendWrite(uiSettingsPath(c), "privacy_consent", 3)
	check("unrelated receipts", target, false)
	appendWrite(uiSettingsPath(c), "settings_update", 4)
	check("rollback", before, false)
	check("committed", target, true)
	translated := target
	translated.Label = "translated label"
	check("same control after translation", translated, true)
	target.States = []string{"offscreen"}
	check("offscreen value", target, false)
	if ok, err := uiSelectionSaved(c, 4, before, before.Value, []Node{before}); err != nil || !ok {
		t.Fatalf("reselecting an unchanged value should not require a new write: %t, %v", ok, err)
	}
	if err := os.WriteFile(trace, []byte("invalid JSON\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := uiSelectionSaved(c, 4, before, translated.Value, []Node{translated}); err == nil {
		t.Fatal("invalid trace silently treated as pending")
	}
}

func TestUIGeometrySeparatesClientPixelsFromDeviceDPI(t *testing.T) {
	g, err := uiDecodeGeometry([]byte(`{"width":1470,"height":930,"dpi":144}`))
	if err != nil || g.Width != 1470 || g.Height != 930 || g.DPI != 144 {
		t.Fatalf("geometry = %+v, %v", g, err)
	}
	if _, err := uiDecodeGeometry([]byte(`{"width":0,"height":930,"dpi":144}`)); err == nil {
		t.Fatal("accepted zero-sized window")
	}
	r := uiPixelRect(Rect{X: 20, Y: 30, Width: 40, Height: 30}, Rect{X: 10, Y: 20, Width: 980, Height: 620}, image.Rect(0, 0, 1470, 930))
	if r != image.Rect(15, 15, 75, 60) {
		t.Fatalf("node mapped to %v", r)
	}
}

func TestUISourceLayoutRejectsOldControlsAndWrongOrder(t *testing.T) {
	nodes := []Node{
		{Label: "Automatic read interval", Bounds: Rect{Y: 40, Width: 170, Height: 15}},
		{Label: "Claude Code", Role: "switch", Bounds: Rect{Y: 85, Width: 36, Height: 22}},
		{Label: "Codex", Role: "switch", Bounds: Rect{Y: 120, Width: 36, Height: 22}},
		{Label: "WorkBuddy", Role: "switch", Bounds: Rect{Y: 155, Width: 36, Height: 22}},
		{Label: "WorkBuddy AI", Role: "switch", Bounds: Rect{Y: 190, Width: 36, Height: 22}},
		{Label: "Antigravity CLI", Role: "switch", Bounds: Rect{Y: 225, Width: 36, Height: 22}},
		{Label: uiLegacyIDEName, Role: "switch", Bounds: Rect{Y: 260, Width: 36, Height: 22}},
		{Label: "CodeBuddy CLI", Role: "switch", Bounds: Rect{Y: 295, Width: 36, Height: 22}},
		{Label: "ZCode", Role: "switch", Bounds: Rect{Y: 330, Width: 36, Height: 22}},
		{Label: "DeepSeek Harness", Role: "switch", Bounds: Rect{Y: 365, Width: 36, Height: 22}},
		{Label: "Xiaomi MiMo", Role: "switch", Bounds: Rect{Y: 400, Width: 36, Height: 22}},
		{Label: "Qoder", Role: "switch", Bounds: Rect{Y: 435, Width: 36, Height: 22}},
		{Label: "Qoder CN", Role: "switch", Bounds: Rect{Y: 470, Width: 36, Height: 22}},
		{Label: "OpenCode", Role: "switch", Bounds: Rect{Y: 505, Width: 36, Height: 22}},
	}
	if err := uiValidateSources(nodes, false); err != nil {
		t.Fatalf("valid compact source rows: %v", err)
	}
	if err := uiValidateSources(append(nodes, Node{Label: "Automatically discover paths", Role: "switch", Bounds: Rect{Y: 95, Width: 36, Height: 22}}), false); err == nil {
		t.Fatal("accepted obsolete source switch")
	}
	nodes[2].Bounds.Y = 81
	if err := uiValidateSources(nodes, false); err == nil {
		t.Fatal("accepted incorrect source row order")
	}
}

func TestZCodeRecoveryAnchorMeasuresVisibleRowAgainstInnerViewport(t *testing.T) {
	w := Window{ContentBounds: Rect{Width: 1280, Height: 820}}
	const table, model = "Request details", "recovery-model-191"
	sample := func(tableY, viewportY, rowY, headingY float64) (recoveryAnchorSample, bool) {
		return uiRecoveryAnchorInTree([]Node{
			{ID: "page", Role: "scroll", Label: "Usage summary", Bounds: w.ContentBounds},
			{ID: "heading", Parent: "page", Role: "heading", Label: "Usage summary", Bounds: Rect{Y: headingY}},
			{ID: "table", Parent: "page", Role: "table", Label: table, Bounds: Rect{X: 50, Y: tableY, Width: 1180, Height: 452}},
			{ID: "viewport", Parent: "table", Role: "group", Bounds: Rect{X: 50, Y: viewportY, Width: 1180, Height: 420}},
			{ID: "item", Parent: "viewport", Role: "listItem", Label: "fixture request"},
			{ID: "row", Parent: "item", Role: "row", Bounds: Rect{X: 50, Y: rowY, Width: 1168, Height: 40}},
			{ID: "model", Parent: "row", Role: "text", Label: model},
		}, w, table, "row", model)
	}
	before, ok := sample(327, 359, 720, -905)
	if !ok || before.innerY() != 361 || !before.OuterHeadingAvailable || before.OuterHeadingY != -905 {
		t.Fatalf("missing same-tree anchor coordinates: %+v", before)
	}
	// A different enclosing page and table position does not change the
	// row's offset inside its own virtual list.
	reflow, ok := sample(310, 356, 717, -915)
	if !ok || !before.preserves(reflow) {
		t.Fatalf("outer reflow was mistaken for a scroll jump: before=%+v after=%+v", before, reflow)
	}
	jump, ok := sample(310, 356, 703.23, -915)
	if !ok || before.preserves(jump) {
		t.Fatalf("a real 13.77px drift inside the viewport passed: before=%+v after=%+v", before, jump)
	}
	if _, ok := sample(327, 359, 755, -905); ok {
		t.Fatal("partly clipped row was accepted as a retained visible anchor")
	}
}

func TestUIReadDurationRequiresMeaningfulVisibleInterval(t *testing.T) {
	const poll = 75 * time.Millisecond
	if uiFullReadDuration(500*time.Millisecond, poll) || !uiFullReadDuration(950*time.Millisecond, poll) || !uiFullReadDuration(time.Second, poll) {
		t.Fatal("the visible Reading status must last one second with only one poll of measurement tolerance")
	}
}

func TestUIRegistryAndMetricUseActualSummaryValue(t *testing.T) {
	scenarios := uiScenarios()
	for _, name := range []string{"ui-refresh", "ui-system", "ui-collection-status", "ui-source-paths", "ui-antigravity-ide"} {
		if scenarios[name] == nil {
			t.Fatalf("scenario %s not registered", name)
		}
	}
	if len(scenarios) != 5 {
		t.Fatalf("registry = %v", scenarios)
	}
	nodes := []Node{
		{ID: "caption", Parent: "hero", Label: "Requests", Bounds: Rect{X: 80, Y: 130, Width: 40, Height: 12}},
		{Parent: "hero", Label: "999", Bounds: Rect{X: 410, Y: 146, Width: 25, Height: 30}},
		{Parent: "semantic-wrapper", Label: "1,204", Bounds: Rect{X: 80, Y: 146, Width: 45, Height: 30}},
		{Parent: "table", Label: "Requests", Bounds: Rect{X: 120, Y: 400, Width: 40, Height: 12}},
	}
	if count, ok := uiRequestMetric(nodes); !ok || count != 1204 {
		t.Fatalf("hero request count = %d, %t", count, ok)
	}
}

func TestUIControlContrastSamplesTheStrokeAndGlyphSeparately(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 100, 60))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	r := image.Rect(15, 15, 85, 45)
	draw.Draw(img, image.Rect(15, 20, 16, 40), image.NewUniform(color.RGBA{90, 90, 90, 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(40, 24, 53, 26), image.Black, image.Point{}, draw.Src)
	stroke, glyph, err := uiControlContrast(img, r)
	if err != nil || stroke < 3 || glyph < 10 {
		t.Fatalf("stroke=%g and text=%g (%v)", stroke, glyph, err)
	}
	draw.Draw(img, image.Rect(15, 20, 16, 40), image.NewUniform(color.RGBA{200, 200, 200, 255}), image.Point{}, draw.Src)
	stroke, glyph, err = uiControlContrast(img, r)
	if err != nil || stroke >= 3 || glyph < 10 {
		t.Fatalf("light outline regression lost: stroke=%g text=%g (%v)", stroke, glyph, err)
	}
}

func TestUIChartRowsRequireSeparateCompleteLabels(t *testing.T) {
	rows := []Node{
		{Role: "text", Label: "Claude Haiku", Bounds: Rect{X: 20, Y: 150, Width: 98, Height: 14}},
		{Role: "text", Label: "Claude Sonnet", Bounds: Rect{X: 20, Y: 180, Width: 108, Height: 14}},
		{Role: "text", Label: "Claude Opus", Bounds: Rect{X: 20, Y: 210, Width: 96, Height: 14}},
	}
	plot := Rect{X: 150, Y: 140, Width: 700, Height: 90}
	if n, err := uiModelBands(rows, plot); err != nil || len(n) != 3 {
		t.Fatalf("model bands %v (%v)", n, err)
	}
	rows[1].Bounds.Y = 151
	if _, err := uiModelBands(rows, plot); err == nil {
		t.Fatal("overlapping model rows were accepted")
	}
	if _, err := uiModelBands(rows[:1], plot); err == nil {
		t.Fatal("incomplete model rows were accepted")
	}
}

func TestUISystemFixtureHasExplicitPricesAndThreeStableModelBands(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	c := &Case{Root: root, Data: filepath.Join(root, "tokenscope")}
	if err := uiSeed(c, nil); err != nil {
		t.Fatal(err)
	}
	if err := uiSeedCharts(c); err != nil {
		t.Fatal(err)
	}
	disc := discovery.ContextForAcceptance(root, discovery.StartupEnv{})
	svc := report.NewService(report.ServiceConfig{})
	defer svc.Close()
	reported, err := svc.Summary(t.Context(), report.SummaryOptions{DataDir: c.Data, AcceptanceRoot: root, Discovery: &disc, By: aggregate.ByModel})
	if err != nil || reported.Totals.Requests != 6 || reported.Totals.CostUSD.String() != strings.TrimPrefix(uiChartCostExact, "$") || !reported.Totals.HasEstimatedCost || reported.Totals.CostPartiallyUnknown {
		t.Fatalf("real isolated fixture: requests=%d cost=%s estimated=%t partiallyUnknown=%t, %v", reported.Totals.Requests, reported.Totals.CostUSD, reported.Totals.HasEstimatedCost, reported.Totals.CostPartiallyUnknown, err)
	}
	eligible := 0
	for _, g := range reported.Groups {
		if g.Requests == 2 && !g.UnknownPricing {
			eligible++
		}
	}
	if eligible != 3 {
		t.Fatalf("fixture should have three individually priced model bands: %+v", reported.Groups)
	}
}

func TestUIReducedMotionNativeProbeAtAllThreeZooms(t *testing.T) {
	for _, zoom := range []float64{1, 1.5, 2} {
		c := &Case{details: map[string]any{}}
		if err := uiHeadlessZoomAndMotion(c, zoom); err != nil {
			t.Fatalf("zoom=%g: %v", zoom, err)
		}
	}
}

func TestUIColorComponentBoundaryUsesAdjacentSurfaceNotItsGlyphFill(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 100, 60))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{30, 30, 30, 255}), image.Point{}, draw.Src)
	r := image.Rect(15, 15, 85, 45)
	draw.Draw(img, r, image.NewUniform(color.RGBA{50, 50, 50, 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(15, 20, 16, 40), image.NewUniform(color.RGBA{121, 121, 121, 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(40, 24, 53, 26), image.White, image.Point{}, draw.Src)
	stroke, glyph, err := uiControlContrast(img, r)
	if err != nil || stroke < 3 || glyph < 10 {
		t.Fatalf("stroke should use surrounding surface, glyph should use button fill: %.2f %.2f, %v", stroke, glyph, err)
	}
}

func TestUIChartAnimationWitnessRejectsStaticReplacement(t *testing.T) {
	samples, err := uiHeadlessChartWitness()
	if err != nil || samples[0] < 1 || samples[1] <= samples[0] || samples[2] <= samples[1] {
		t.Fatalf("painted chart transition pixel counts = %v, %v", samples, err)
	}
}

func TestUIChartPaintProofRejectsEndpointsAndUnrelatedTrace(t *testing.T) {
	raw := []byte(`{"event":"query_began","revision":"model-1"}
{"event":"chart_transition_painted","dimension":"model","revision":"model-1","progress":1,"before":0,"painted":40,"target":40}
{"event":"chart_transition_painted","dimension":"model","revision":"model-1","progress":0.5,"before":25,"painted":25,"target":40}
{"event":"chart_transition_painted","dimension":"project","revision":"project-1","progress":0.5,"before":0,"painted":20,"target":40}
`)
	if _, ok, err := uiFindChartPaint(raw); err != nil || ok {
		t.Fatalf("static/foreign paint accepted: ok=%v err=%v", ok, err)
	}
	raw = append(raw, []byte(`{"event":"chart_transition_painted","dimension":"model","revision":"model-2","progress":0.5,"before":0,"painted":20,"target":40}
{"event":`)...)
	got, ok, err := uiFindChartPaint(raw)
	if err != nil || !ok || got.Revision != "model-2" || got.Painted != 20 {
		t.Fatalf("intermediate drawing witness: %+v ok=%v err=%v", got, ok, err)
	}
}

func TestUISourceResetRequiresPersistedDefaultAndPreservesDisabled(t *testing.T) {
	custom := &settings.SourceConfig{Enabled: false, AutoDiscover: false, AdditionalPaths: []settings.AdditionalSourcePath{{Path: "isolated-old", Enabled: true}}}
	enabled := settings.DefaultSourceConfig()
	disabled := enabled
	disabled.Enabled = false
	if uiResetSettled(custom) || uiResetSettled(&enabled) || uiResetSettled(nil) || !uiResetSettled(&disabled) {
		t.Fatal("closing the modal is not evidence of default discovery while keeping the disabled switch")
	}
}
