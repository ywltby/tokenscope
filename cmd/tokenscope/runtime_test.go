package main

import (
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func TestNativeWindowStartsWithMatchingCanvas(t *testing.T) {
	for _, tc := range []struct {
		dark bool
		hex  string
	}{{true, "#0B0E14"}, {false, "#E3E8EF"}} {
		got := nativeWindowOptions(tc.dark)
		if got.BackgroundColor != tc.hex || !got.UseContentSize || got.Width != 1280 || got.Height != 820 || got.MinWidth != 980 || got.MinHeight != 620 {
			t.Fatalf("wrong first frame options: %+v want %s", got, tc.hex)
		}
	}
}

func TestInitialQueryDropsDisabledAppAndDrill(t *testing.T) {
	s := settings.Default()
	s.UI = &settings.UISettings{ViewFilters: &settings.ViewFilters{
		By: "model", Agent: "antigravity-ide", Preset: &settings.RangePreset{Kind: "days", Days: 7},
		Drill: &settings.EventDrill{Type: "model", Key: "stored", Label: "Stored"},
	}}
	got, label := initialQuery(report.SummaryOptions{}, s)
	if got.Options.Agent != nil || got.Events.Model != nil || got.LegacyModel || label != "" ||
		got.Options.By != "model" || got.Options.Range.Days == nil || *got.Options.Range.Days != 7 {
		t.Fatalf("restored disabled app or lost unaffected filters: %+v %q", got, label)
	}
}

func TestInitialQueryRestoresSavedLegacyDrill(t *testing.T) {
	s := settings.Default()
	s.UI = &settings.UISettings{ViewFilters: &settings.ViewFilters{By: "model", Agent: "codex", RollupsMode: "detail_only",
		Preset: &settings.RangePreset{Kind: "custom", Start: "2026-12-02T12:00", End: "now"},
		Drill:  &settings.EventDrill{Type: "model", Key: "old-id", Label: "Stored label"},
	}}
	got, label := initialQuery(report.SummaryOptions{}, s)
	if !got.LegacyModel || got.Events.Model == nil || *got.Events.Model != "old-id" || label != "Stored label" ||
		got.Options.By != "model" || got.Options.Agent == nil || *got.Options.Agent != "codex" || got.Options.Rollups != report.DetailOnly ||
		!got.Options.Range.UntilNow || got.Options.Range.StartAt == nil || *got.Options.Range.StartAt != "2026-12-02T12:00" {
		t.Fatalf("saved filters not restored: %+v %q", got, label)
	}
}

func TestInitialQueryUsesEffectiveTimezone(t *testing.T) {
	for _, tc := range []struct{ stored, want string }{
		{"", "Asia/Shanghai"}, {"Invalid/Zone", "Asia/Shanghai"}, {"UTC", "UTC"}, {"local", "local"},
	} {
		s := settings.Default()
		if tc.stored != "" {
			s.Timezone = &tc.stored
		}
		spec, _ := initialQuery(report.SummaryOptions{}, s)
		if tz := spec.Options.Timezone; tz == nil || *tz != tc.want {
			t.Errorf("stored %q: query timezone %v, want %q", tc.stored, tz, tc.want)
		}
	}
}

func TestClockRefreshFollowsRangeAndReportingTimezone(t *testing.T) {
	day, hours := uint32(7), uint32(24)
	zone := "Asia/Shanghai"
	h := query.QueryHandle{AsOf: "2026-12-03T15:58:00Z"}
	sameDay := time.Date(2026, 12, 3, 15, 59, 0, 0, time.UTC)
	nextDay := sameDay.Add(time.Minute)
	for _, tc := range []struct {
		name string
		r    timeutil.QueryRangeOptions
		now  time.Time
		want bool
	}{
		{"all", timeutil.QueryRangeOptions{}, nextDay, false},
		{"same reporting day", timeutil.QueryRangeOptions{Days: &day}, sameDay, false},
		{"new reporting day", timeutil.QueryRangeOptions{Days: &day}, nextDay, true},
		{"rolling", timeutil.QueryRangeOptions{RollingHours: &hours}, sameDay, true},
	} {
		opts := report.SummaryOptions{Timezone: &zone, Range: tc.r}
		if got := clockMoved(opts, h, tc.now); got != tc.want {
			t.Errorf("%s clockMoved=%v want %v", tc.name, got, tc.want)
		}
	}
}
