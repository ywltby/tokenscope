package views

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/locales"
)

func tableTextBounds(t *testing.T, tt *ui.Tester, table, value string) ui.Rect {
	t.Helper()
	grid, ok := tt.AccessByRole(ui.RoleTable, table)
	if !ok {
		t.Fatalf("missing table %q", table)
	}
	for _, n := range tt.AccessAll() {
		if (n.Role == ui.RoleText || n.Role == ui.RoleButton) && n.Name == value && !n.Offscreen &&
			n.Bounds.Y >= grid.Bounds.Y && n.Bounds.Y < grid.Bounds.Y+grid.Bounds.H {
			return n.Bounds
		}
	}
	t.Fatalf("missing %q in %s", value, table)
	return ui.Rect{}
}

func dragCopyTableText(t *testing.T, tt *ui.Tester, table, value string) {
	t.Helper()
	r := tableTextBounds(t, tt, table, value)
	tt.SetClipboard("unchanged")
	y := r.Y + r.H/2
	tt.Press(r.X+1, y)
	tt.Move(r.X+r.W/2, y)
	tt.Move(r.X+r.W-1, y)
	tt.Release(r.X+r.W-1, y)
	tt.Key(ui.Cmd, ui.KeyC)
	if got := tt.Clipboard(); got != value {
		t.Errorf("%s copied %q, want %q", table, got, value)
	}
	tt.Move(2, 2)
	tt.Frame()
}

func TestDashboardTableCopy(t *testing.T) {
	b, f := testUsage(t)
	f.r.Groups[0].Requests = 194071
	f.r.Groups[0].Tokens.Output = bigint.FromUint64(138303333)
	f.r.Totals = f.r.Groups[0]
	f.events = []query.EventRow{{
		RowID: "sample", TS: "2026-12-20", Agent: model.Codex, Model: "raw/model", Project: "示例项目",
		Input: bigint.FromUint64(200), Output: bigint.FromUint64(4567),
		CacheWrite: bigint.FromUint64(23), CacheRead: bigint.FromUint64(1000),
	}, {RowID: "mimo", Agent: model.MiMo, Project: "MiMo-root"}}
	<-b.Dashboard.Refresh(controller.RefreshFilter)
	drills := 0
	b.OnQueryChange = func(report.SummaryOptions) { drills++ }
	tt := newViewTester(readyRoot(t, b).Render, 1280, 1460)
	tt.SetLocale("en")
	tt.Frame()
	for _, text := range []string{"Model", "Confirmed model", "126", "42", "138,303,333", "194,071", "Total", "$1.01"} {
		dragCopyTableText(t, tt, "Aggregation", text)
		if drills != 0 || tt.HasText("Clear drilldown") || tt.HasText("Row cost") {
			t.Fatalf("dragging %q activated a row or pinned a popover", text)
		}
	}
	for _, text := range []string{"2026-12-20", "Codex", "raw/model", "示例项目", "1,223", "4,567", "23", "1,000", "Unknown", "MiMo-root"} {
		dragCopyTableText(t, tt, "Request details", text)
	}
	if header, ok := tt.AccessByRole(ui.RoleColumnHeader, locales.In("en").Time()); !ok || header.Focusable || header.Sort != ui.SortNone {
		t.Fatal("request details should keep plain column headers")
	}
	for _, tc := range []struct{ table, label, panel string }{
		{"Request details", "MiMo-root", "No working directory recorded"},
		{"Aggregation", "$1.01", "Row cost"},
	} {
		r := tableTextBounds(t, tt, tc.table, tc.label)
		tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
		tt.Move(2, 2)
		tt.Frame()
		present(t, tt, tc.panel)
		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		absent(t, tt, tc.panel)
	}
	r := tableTextBounds(t, tt, "Aggregation", "Confirmed model")
	tt.SetClipboard("unchanged")
	y := r.Y + r.H/2
	tt.Press(r.X+r.W-1, y)
	tt.Move(r.X+1, y)
	tt.Release(r.X+1, y)
	tt.RightClickAt(r.X+r.W/2, y)
	if err := tt.ChooseMenuItem("Copy"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.Clipboard() != "Confirmed model" || drills != 0 {
		t.Fatalf("reverse selection copied %q and triggered %d drilldowns", tt.Clipboard(), drills)
	}
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	eventuallyFrame(t, tt, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.filter.Model != nil && *f.filter.Model == "stats-id"
	})
	if drills != 1 {
		t.Fatalf("single click caused %d drilldowns", drills)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Key(0, ui.KeySpace)
	if drills != 3 {
		t.Fatalf("row did not respond to Enter and Space after a text click: %d drilldowns", drills)
	}
}

func TestPriceTableCopy(t *testing.T) {
	var v SettingsView
	state := Result[report.PricingView]{Known: true}
	rate, err := decimal.ParseInput("1234.1234")
	if err != nil {
		t.Fatal(err)
	}
	state.Value.Entries = []pricing.PricingEntry{{Source: "models.dev", Prefix: "sample/model", Input: pricing.FixedRate(rate)}}
	tt := newViewTester(func(c *ui.Context) {
		v.priceRows(c, locales.In("en"), "en", false, state, 300)
	}, 980, 620)
	tt.Frame()
	for _, text := range []string{"sample/model", "models.dev", "$1,234.1234"} {
		dragCopyTableText(t, tt, "Model pricing", text)
	}
}
