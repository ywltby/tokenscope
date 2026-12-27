package views

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func TestDashboardQoderModelLabels(t *testing.T) {
	var events []model.UsageEvent
	for _, label := range []string{"dfmodel", "qfmodel", "gfmodel", "auto", "Auto", model.UnknownModel} {
		events = append(events, model.UsageEvent{Agent: model.QoderCN, Model: label, ModelMissing: true, ObservedRequests: 3, InputTokens: 10})
	}
	a, err := aggregate.Aggregate(events, aggregate.ByModel, time.UTC, nil)
	if err != nil || len(a.DataGroups()) != 6 || a.Totals.Requests != 18 || a.Totals.TotalCostUSD != nil {
		t.Fatalf("incorrect route aggregation %+v, %v", a, err)
	}
	var d controller.Dashboard
	d.Summary = report.SummaryReport{By: a.By, Groups: a.Groups, Totals: a.Totals}
	d.Query.QueryID = "routes"
	var v DashboardView
	v.spec.Options.By = a.By
	tt := newViewTester(func(c *ui.Context) {
		lang := c.Locale()
		v.aggregation(c, theme.Palette(false), locales.In(lang), lang, false, d, &Business{}, 820)
	}, 980, 620)
	for _, lang := range []string{"zh-Hans", "en"} {
		tt.SetLocale(lang)
		tt.Frame()
		m := locales.In(lang)
		for _, label := range []string{"dfmodel", "qfmodel", "gfmodel", "auto", "Auto", m.UnknownModel()} {
			if row, ok := tt.AccessByRole(ui.RoleRow, label); !ok || !row.Focusable {
				t.Errorf("missing %s row %q: %v", lang, label, tt.Texts())
			}
		}
	}
}

func TestPartialModelUsageTooltips(t *testing.T) {
	var d controller.Dashboard
	d.Query.QueryID = "partial"
	d.Summary.By = aggregate.ByModel
	d.Summary.Groups = []aggregate.Group{
		{Key: "qfmodel", PartialUsage: true, Requests: 17, Tokens: model.TokenCounts{Input: 90, Output: 5, CacheRead: 10}.ToBig()},
		{Key: "auto", Requests: 2, Tokens: model.TokenCounts{Input: 42}.ToBig()},
	}
	d.Summary.Totals = aggregate.Group{Requests: 19, Tokens: model.TokenCounts{Input: 150, Output: 9, CacheRead: 10}.ToBig()}
	var v DashboardView
	tt := newViewTester(func(c *ui.Context) {
		lang := c.Locale()
		v.aggregation(c, theme.Palette(false), locales.In(lang), lang, false, d, &Business{}, 620)
	}, 980, 620)
	for _, lang := range []string{"zh-Hans", "en"} {
		tt.SetLocale(lang)
		tt.Frame()
		m := locales.In(lang)
		absent(t, tt, m.UsageLowerBound())
		absent(t, tt, m.UnassignedUsage())
		for _, tc := range []struct{ value, hint string }{
			{"≥100", m.UsageLowerBound()}, {"≥5", m.UsageLowerBound()}, {"≥10", m.UsageLowerBound()},
			{"—", m.UnassignedUsage()}, {"17", ""}, {"42", ""}, {"160", ""},
		} {
			n, ok := tt.AccessByRole(ui.RoleText, tc.value)
			if !ok || n.Description != tc.hint {
				t.Fatalf("%s %s description = %q, want %q", lang, tc.value, n.Description, tc.hint)
			}
			tt.Move(n.Bounds.X+n.Bounds.W/2, n.Bounds.Y+n.Bounds.H/2)
			tt.Advance(time.Second)
			for _, hint := range []string{m.UsageLowerBound(), m.UnassignedUsage()} {
				if tt.HasText(hint) != (hint == tc.hint) {
					t.Fatalf("%s hovering %s: %v", lang, tc.value, tt.Texts())
				}
			}
		}
		dragCopyTableText(t, tt, m.Aggregation(), "≥100")
	}
}

func TestOpenCodeBalanceTooltip(t *testing.T) {
	var d controller.Dashboard
	d.Query.QueryID = "opencode-balance"
	d.Summary.By = aggregate.ByDay
	d.Summary.Groups = []aggregate.Group{{Key: "2026-12-27", Tokens: model.TokenCounts{Input: 11, Output: 7}.ToBig(), Requests: 1}}
	d.Summary.Totals = aggregate.Group{Requests: 1, Tokens: model.TokenCounts{Input: 21, Output: 9, CacheRead: 8}.ToBig(), SessionBalance: model.TokenCounts{Input: 10, Output: 2, CacheRead: 8}.ToBig()}
	var v DashboardView
	tt := newViewTester(func(c *ui.Context) {
		lang := c.Locale()
		v.aggregation(c, theme.Palette(false), locales.In(lang), lang, false, d, &Business{}, 620)
	}, 980, 620)
	for _, lang := range []string{"zh-Hans", "en"} {
		tt.SetLocale(lang)
		tt.Frame()
		m := locales.In(lang)
		for _, tc := range []struct{ label, hint string }{{"29", m.OpenCodeBalance("18")}, {"9", m.OpenCodeBalance("2")}, {"8", m.OpenCodeBalance("8")}, {"11", ""}, {"7", ""}} {
			n, ok := tt.AccessByRole(ui.RoleText, tc.label)
			if !ok || n.Description != tc.hint {
				t.Fatalf("%s %q: %q want %q", lang, tc.label, n.Description, tc.hint)
			}
			tt.Move(n.Bounds.X+n.Bounds.W/2, n.Bounds.Y+n.Bounds.H/2)
			tt.Advance(time.Second)
			if tc.hint != "" && !tt.HasText(tc.hint) {
				t.Fatalf("tooltip %s: %v", tc.label, tt.Texts())
			}
		}
	}
}

func TestQoderRequestUsageShowsFullAndInputOnlyRows(t *testing.T) {
	const table = "Request details"
	var d controller.Dashboard
	d.Query.QueryID = "requests"
	d.Events.Rows = []query.EventRow{
		{Agent: model.QoderCN, RowID: "2", TS: "2026-12-26 02:00:00", Model: "qfmodel", PartialUsage: true, Prompt: 900},
		{Agent: model.Qoder, RowID: "1", TS: "2026-12-26 01:00:00", Model: "dfmodel", Input: bigint.FromUint64(30), Output: bigint.FromUint64(4), CacheRead: bigint.FromUint64(30), CacheWrite: bigint.FromUint64(5)},
	}
	d.Events.Total = 2
	var v DashboardView
	tt := newViewTester(func(c *ui.Context) {
		v.details(c, theme.Palette(false), locales.In("en"), "en", false, d, &Business{}, 620)
	}, 1280, 620)
	tt.SetLocale("en")
	tt.Frame()
	for col, want := range map[int][]string{
		1: {"2026-12-26 02:00:00", "2026-12-26 01:00:00"},
		3: {"qfmodel", "dfmodel"}, 5: {"900", "65"}, 6: {"—", "4"}, 7: {"—", "5"}, 8: {"—", "30"},
	} {
		if got := dashboardColumn(t, tt, table, col); !slices.Equal(got, want) {
			t.Errorf("column %d = %v, want %v", col, got, want)
		}
	}
}

func TestModelTooltipUsesOnlyRecordedSettings(t *testing.T) {
	var d controller.Dashboard
	d.Query.QueryID = "codex-settings"
	d.Events.Rows = []query.EventRow{
		{Agent: model.Codex, RowID: "1", Model: "raw/gpt-5", RequestSettings: model.RequestSettings{SpeedTier: "Fast", ReasoningEffort: "xhigh"}},
		{Agent: model.Codex, RowID: "2", Model: "only-tier", RequestSettings: model.RequestSettings{SpeedTier: "Ultrafast"}},
		{Agent: model.Codex, RowID: "3", Model: "only-effort", RequestSettings: model.RequestSettings{ReasoningEffort: "persistent"}},
		{Agent: model.Codex, RowID: "4", Model: "older"},
		{Agent: model.WorkBuddy, RowID: "5", Model: "other", RequestSettings: model.RequestSettings{SpeedTier: "Fast"}},
		{Agent: model.ClaudeCode, RowID: "6", Model: "raw/claude", RequestSettings: model.RequestSettings{SpeedTier: "Fast", ReasoningEffort: "max"}},
		{Agent: model.DeepSeekHarness, RowID: "7", Model: "raw/deepseek", RequestSettings: model.RequestSettings{ReasoningEffort: "high"}},
		{Agent: model.OpenCode, RowID: "8", Model: "raw/OC-v1", RequestSettings: model.RequestSettings{ReasoningEffort: "medium"}},
		{Agent: model.OpenCode, RowID: "9", Model: model.UnknownModel, ModelMissing: true},
	}
	d.Events.Total = uint64(len(d.Events.Rows))
	var v DashboardView
	tt := newViewTester(func(c *ui.Context) {
		lang := c.Locale()
		v.details(c, theme.Palette(false), locales.In(lang), lang, false, d, &Business{}, 620)
	}, 980, 620)
	for _, lang := range []string{"en", "zh-Hans"} {
		tt.SetLocale(lang)
		tt.Frame()
		m := locales.In(lang)
		both := m.RequestSpeedTier("Fast") + "\n" + m.RequestReasoningEffort("xhigh")
		absent(t, tt, both)
		for _, tc := range []struct{ label, hint string }{
			{"raw/gpt-5", both}, {"only-tier", m.RequestSpeedTier("Ultrafast")},
			{"only-effort", m.RequestReasoningEffort("persistent")}, {"older", ""}, {"other", ""},
			{"raw/claude", m.RequestSpeedTier("Fast") + "\n" + m.RequestReasoningEffort("max")}, {"raw/deepseek", m.RequestReasoningEffort("high")},
			{"raw/OC-v1", m.RequestReasoningEffort("medium")}, {m.UnknownModel(), m.OpenCodeMissingModel()},
		} {
			n, ok := tt.AccessByRole(ui.RoleText, tc.label)
			if !ok || n.Description != tc.hint {
				t.Fatalf("%s %s hint %q, want %q", lang, tc.label, n.Description, tc.hint)
			}
			tt.Move(n.Bounds.X+n.Bounds.W/2, n.Bounds.Y+n.Bounds.H/2)
			tt.Advance(time.Second)
			if tc.hint != "" && !tt.HasText(tc.hint) || tt.HasText(both) != (tc.hint == both) {
				t.Fatalf("hover %s: %v", tc.label, tt.Texts())
			}
		}
		dragCopyTableText(t, tt, m.Detail(), "raw/gpt-5")
		dragCopyTableText(t, tt, m.Detail(), "raw/OC-v1")
	}
}

func TestDashboardDistinguishesUnspecifiedCodexModel(t *testing.T) {
	a, err := aggregate.Aggregate([]model.UsageEvent{
		{Agent: model.Codex, Model: model.CodexUnknownModel, InputTokens: 7, OutputTokens: 3},
		{Agent: model.Codex, Model: "unknown", InputTokens: 7, OutputTokens: 3},
	}, aggregate.ByModel, time.UTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	var d controller.Dashboard
	d.Summary = report.SummaryReport{By: a.By, Groups: a.Groups, Totals: a.Totals}
	d.Query.QueryID = "models"
	var v DashboardView
	v.spec.Options.By = a.By
	tt := newViewTester(func(c *ui.Context) {
		lang := c.Locale()
		v.aggregation(c, theme.Palette(false), locales.In(lang), lang, false, d, &Business{}, 820)
	}, 1280, 820)
	for _, tc := range []struct{ locale, label string }{{"en", "Unspecified model"}, {"zh-Hans", "未指定模型"}} {
		tt.SetLocale(tc.locale)
		tt.Frame()
		for _, label := range []string{tc.label, "unknown"} {
			if n, ok := tt.AccessByRole(ui.RoleRow, label); !ok || !n.Focusable {
				t.Fatalf("%s missing model row %q: %v", tc.locale, label, tt.Texts())
			}
		}
	}
}

func TestDashboardRetainsLiteralTotalBeyondFirstBatch(t *testing.T) {
	const literal = "合计"
	events := make([]model.UsageEvent, 205)
	for i := range events {
		events[i] = model.UsageEvent{Agent: model.Codex, Model: fmt.Sprintf("model-%03d", i), InputTokens: 1, TS: time.Unix(1234567, 0)}
	}
	events[len(events)-1].Model = literal
	a, err := aggregate.Aggregate(events, aggregate.ByModel, time.UTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	if last := a.DataGroups()[len(events)-1]; last.Key != literal {
		t.Fatalf("fixture needs a real final group named %q: %q", literal, last.Key)
	}
	var d controller.Dashboard
	d.Summary = report.SummaryReport{By: a.By, Groups: a.Groups, Totals: a.Totals}
	d.Query.QueryID = "first"
	var v DashboardView
	v.spec.Options.By = a.By
	calls := 0
	b := &Business{OnQueryChange: func(report.SummaryOptions) { calls++ }}
	tt := newViewTester(func(c *ui.Context) {
		dark, lang := c.Theme().Dark, c.Locale()
		v.aggregation(c, theme.Palette(dark), locales.In(lang), lang, dark, d, b, 820)
	}, 1280, 820)
	tt.SetLocale("en")
	tt.Frame()
	if n, ok := tt.AccessByRole(ui.RoleRow, literal); ok && n.Focusable && !n.Offscreen {
		t.Fatal("final row visible in the first batch")
	}
	// Wake the next batch and then scroll to its end.
	for range 3 {
		tt.Scroll(310, 205, 0, 12000)
		tt.Frame()
	}
	final, ok := tt.AccessByRole(ui.RoleRow, literal)
	if !ok || !final.Focusable || final.Offscreen {
		t.Fatalf("last data row missing after paging: %v", tt.Texts())
	}
	// Localized card headings have different font metrics. Check the
	// visible row relative to its own table, including the header.
	first, ok := tt.AccessByRole(ui.RoleTable, "Aggregation")
	if !ok {
		t.Fatal("missing model table")
	}
	for _, tc := range []struct {
		locale, table, footer string
		dark                  bool
	}{
		{"zh-Hans", "聚合", "合计", true}, {"en", "Aggregation", "Total", false},
	} {
		tt.SetLocale(tc.locale)
		tt.SetDark(tc.dark)
		tt.Frame()
		row, ok := tt.AccessByRole(ui.RoleRow, literal)
		grid, tableOK := tt.AccessByRole(ui.RoleTable, tc.table)
		if !ok || !row.Focusable || row.Offscreen || row.RowIndex != final.RowIndex || row.Bounds.Y-grid.Bounds.Y != final.Bounds.Y-first.Bounds.Y {
			t.Fatalf("%s changed the visible model or its table position: %v in %v -> %v in %v", tc.locale, final.Bounds, first.Bounds, row.Bounds, grid.Bounds)
		}
		labels := dashboardColumn(t, tt, tc.table, 1)
		if !tableOK || grid.RowCount != len(events)+2 || len(labels) < 2 || labels[len(labels)-2] != literal || labels[len(labels)-1] != tc.footer {
			t.Fatalf("rows=%d, last visible labels=%v", grid.RowCount, labels)
		}
	}
	tt.ClickAt(final.Bounds.X+26, final.Bounds.Y+final.Bounds.H/2)
	if filter := v.spec.Events.Model; calls != 1 || filter == nil || *filter != literal {
		t.Fatalf("drill after paging: calls=%d filter=%v", calls, filter)
	}
}
