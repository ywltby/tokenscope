package views

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func TestFileConflictDescribesAffectedRootWithoutEmptyPeer(t *testing.T) {
	rows := []report.SourceStatus{{Agent: model.CodeBuddyCLI, Enabled: true, Diagnostics: []report.SourceFault{{Kind: report.FaultFileConflict, Path: "C:/fixture/projects"}}}}
	for locale, part := range map[string]string{"zh-Hans": "多个应用", "en": "multiple apps"} {
		items := sourceNotices(locales.In(locale), rows)
		if len(items) != 1 || !strings.Contains(items[0].Text, "CodeBuddy CLI") || !strings.Contains(items[0].Text, "C:/fixture/projects") ||
			!strings.Contains(items[0].Text, part) || strings.Contains(items[0].Text, "↔") {
			t.Errorf("%s file conflict had no peer path: %+v", locale, items)
		}
	}
}

func TestDashboardDisabledZCodeNeverRestoresFrozenRuntimeFaults(t *testing.T) {
	busy := report.SourceFault{Kind: report.FaultZCodeBusy, Path: "busy.sqlite"}
	for _, rev := range []uint64{0, 1, 2, 3} {
		rows := []report.SourceStatus{
			{Agent: model.ZCode, Enabled: false, ZCodeRuntimeRevision: rev},
			{Agent: model.ClaudeCode, Enabled: true, Diagnostics: []report.SourceFault{{Kind: report.FaultMissing, Path: "claude-test"}}},
		}
		items := dashboardSourceNotices(locales.In("en"), rows, []report.SourceFault{busy}, 2)
		if len(items) != 1 || !strings.Contains(items[0].Text, "claude-test") {
			t.Errorf("revision %d notices=%+v", rev, items)
		}
	}
	if items := dashboardSourceNotices(locales.In("en"), nil, []report.SourceFault{busy}, 2); len(items) != 1 {
		t.Errorf("missing source status must retain query diagnostics: %+v", items)
	}
}

func TestDashboardDropsEarlierZCodeBusyAfterRecovery(t *testing.T) {
	rows := []report.SourceStatus{{Agent: model.ZCode, Enabled: true, ZCodeRuntimeRevision: 1, Diagnostics: []report.SourceFault{
		{Kind: report.FaultZCodeBusy, Path: "C:/fixture/previously-busy.sqlite"},
		{Kind: report.FaultMissing, Path: "C:/fixture/other.sqlite"},
	}}}
	// A successful query after the status read has no run-time faults.
	items := dashboardSourceNotices(locales.In("en"), rows, nil, 2)
	if len(items) != 1 || !strings.Contains(items[0].Text, "other.sqlite") {
		t.Fatalf("keep discovery diagnostics, not the previous busy result: %+v", items)
	}
}

func TestDashboardKeepsMoreRecentZCodeStatus(t *testing.T) {
	fault := report.SourceFault{Kind: report.FaultZCodeBusy, Path: "C:/fixture/zcode.sqlite"}
	for _, tc := range []struct {
		name           string
		liveRevision   uint64
		frozenRevision uint64
		live, frozen   []report.SourceFault
		want           int
	}{
		{"later live busy", 3, 2, []report.SourceFault{fault}, nil, 1},
		{"later live recovered", 3, 2, nil, []report.SourceFault{fault}, 0},
		{"same round", 3, 3, []report.SourceFault{fault}, []report.SourceFault{fault}, 1},
		{"same round, discovery missed newly visible fault", 3, 3, nil, []report.SourceFault{fault}, 1},
		{"query does not cover ZCode", 3, 0, []report.SourceFault{fault}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []report.SourceStatus{{Agent: model.ZCode, Enabled: true, ZCodeRuntimeRevision: tc.liveRevision, Diagnostics: tc.live}}
			items := dashboardSourceNotices(locales.In("en"), rows, tc.frozen, tc.frozenRevision)
			if len(items) != tc.want {
				t.Fatalf("got %+v, want %d notice(s)", items, tc.want)
			}
		})
	}
}

func TestCodeBuddyIgnoredOverrideIsExplainedInBothSourceNotices(t *testing.T) {
	rows := []report.SourceStatus{{Agent: model.CodeBuddyCLI, Enabled: true, Diagnostics: []report.SourceFault{
		{Kind: report.FaultCodeBuddyEnvIgnored, Path: "CODEBUDDY_CONFIG_DIR"},
	}}}
	for locale, want := range map[string]string{"en": "path is relative", "zh-Hans": "相对路径"} {
		m := locales.In(locale)
		for _, items := range [][]components.Notice{
			sourceNotices(m, rows),
			dashboardSourceNotices(m, rows, nil, 0),
		} {
			if len(items) != 1 || !strings.Contains(items[0].Text, want) || !strings.Contains(items[0].Text, "CODEBUDDY_CONFIG_DIR") {
				t.Fatalf("%s: missing ignored relative override explanation: %+v", locale, items)
			}
		}
	}
}

func TestDashboardClaudeProxyNotice(t *testing.T) {
	for _, lang := range []string{"zh-Hans", "en"} {
		m := locales.In(lang)
		for _, n := range []uint64{0, 1} {
			v := DashboardView{}
			d := controller.Dashboard{Summary: report.SummaryReport{AmbiguousClaudeProxies: n}}
			tt := newViewTester(func(c *ui.Context) {
				v.notices(c, theme.Palette(false), m, d, &Business{}, controller.SourceSnapshot{}, controller.PricingSnapshot{}, nil)
			}, 980, 220)
			if tt.HasText(m.ClaudeProxyUncertain()) != (n != 0) {
				t.Errorf("%s: unexpected proxy notice with %d unresolved identities", lang, n)
			}
		}
	}
}

func TestDashboardDailyOnlyNoticeRequiresEntireRangeToBeRollups(t *testing.T) {
	m := locales.In("zh-Hans")
	for _, tc := range []struct {
		name, detail string
		buckets      uint64
		mode         report.RollupsMode
		want         bool
	}{
		{name: "mixed", detail: "mixed", buckets: 1, mode: report.RollupsAuto},
		{name: "daily only", detail: "rollup_only", buckets: 1, mode: report.RollupsAuto, want: true},
		{name: "no rollup buckets", detail: "rollup_only", mode: report.RollupsAuto},
		{name: "request detail", detail: "detail", buckets: 1, mode: report.RollupsAuto},
		{name: "omitted detail field", buckets: 1, mode: report.RollupsAuto},
		{name: "empty result", mode: report.RollupsAuto},
		{name: "detail only with stale rollup summary", detail: "rollup_only", buckets: 1, mode: report.DetailOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := DashboardView{spec: controller.QuerySpec{Options: report.SummaryOptions{Rollups: tc.mode}}}
			d := controller.Dashboard{Summary: report.SummaryReport{
				Totals:         aggregate.Group{CostDetail: tc.detail},
				RollupCoverage: aggregate.RollupCoverage{RollupBuckets: tc.buckets},
			}}
			tt := newViewTester(func(c *ui.Context) {
				v.notices(c, theme.Palette(false), m, d, &Business{}, controller.SourceSnapshot{}, controller.PricingSnapshot{}, nil)
			}, 640, 220)
			// A second notice can hide in the collapsed list in detail-only mode.
			if _, ok := tt.AccessByRole(ui.RoleButton, m.NoticeExpand()); ok {
				click(t, tt, m.NoticeExpand())
			}
			if got := tt.HasText(m.DailyOnly()); got != tc.want {
				t.Errorf("daily-only notice visible = %t, want %t", got, tc.want)
			}
			if tc.mode == report.DetailOnly {
				present(t, tt, m.DetailOnlyNote())
			}
		})
	}
}

func TestMiMoWorkspaceEvidenceAndStatusRecovery(t *testing.T) {
	for _, locale := range []string{"zh-Hans", "en"} {
		m := locales.In(locale)
		start, cwd := "C:/repo", "C:/repo/pkg"
		for evidence, want := range map[string]string{"direct": m.MimoDirect(cwd), "inherited": m.MimoInherited(cwd), "previous": m.MimoPrevious(cwd)} {
			row := query.EventRow{Agent: model.MiMo, SessionInitialCWD: &start, EventCWD: &cwd, CWDEvidence: evidence}
			if got := miMoWorkspace(row, m); got != want+"\n"+m.MimoInitial(start) {
				t.Fatal(locale, evidence, got)
			}
		}
		if got := miMoWorkspace(query.EventRow{}, m); got != m.MimoNoDirectory() {
			t.Fatal(got)
		}
		fault := report.SourceFault{Kind: report.FaultMiMoLimit, Path: "C:/test.db", Actual: 43, Limit: 42}
		for _, unit := range []string{"events", "bytes", "row_bytes"} {
			fault.Unit = unit
			frozen := []report.SourceFault{fault}
			rows := []report.SourceStatus{{Agent: model.MiMo, Enabled: true, MiMoRuntimeRevision: 1, Diagnostics: []report.SourceFault{{Kind: report.FaultMiMoPending, Actual: 6}, {Kind: report.FaultMiMoEnvIgnored, Path: "MIMOCODE_DB"}}}}
			items := sourceNotices(m, withDatabaseFaults(rows, model.MiMo, frozen, 2))
			if len(items) != 2 || !strings.Contains(items[0].Text, "MIMOCODE_DB") || !strings.Contains(items[1].Text, "43") || !strings.Contains(items[1].Text, "42") || !strings.Contains(items[1].Text, fault.Path) {
				t.Fatal(items)
			}
			rows[0].MiMoRuntimeRevision = 3
			rows[0].Diagnostics = nil
			if got := sourceNotices(m, withDatabaseFaults(rows, model.MiMo, frozen, 2)); len(got) != 0 {
				t.Fatal(got)
			}
			rows[0].Enabled = false
			if got := sourceNotices(m, withDatabaseFaults(rows, model.MiMo, frozen, 4)); len(got) != 0 {
				t.Fatal(got)
			}
		}
	}
}

func TestMiMoBadUsageNoticesExplainRejection(t *testing.T) {
	for _, locale := range []string{"zh-Hans", "en"} {
		seen := map[string]bool{}
		for _, k := range []report.SourceFaultKind{"mimo_usage_missing", "mimo_usage_negative", "mimo_usage_invalid", "mimo_usage_overflow", "mimo_usage_total"} {
			items := sourceNotices(locales.In(locale), []report.SourceStatus{{Agent: model.MiMo, Enabled: true, Diagnostics: []report.SourceFault{{Kind: k, Actual: 41}}}})
			if len(items) != 1 || !strings.Contains(items[0].Text, "41") || seen[items[0].Text] {
				t.Fatal(locale, k, items)
			}
			seen[items[0].Text] = true
		}
	}
}

func TestQoderFaultNoticesAndRuntimeRecovery(t *testing.T) {
	for _, locale := range []string{"zh-Hans", "en"} {
		m := locales.In(locale)
		seen := map[string]bool{}
		for _, k := range []report.SourceFaultKind{
			report.FaultQoderKeyMissing,
			report.FaultQoderDecryption,
			report.FaultQoderMalformed,
			report.FaultQoderProjectRoot,
			report.FaultQoderAmbiguous,
			report.FaultQoderConflict,
		} {
			items := sourceNotices(m, []report.SourceStatus{{
				Agent:       model.QoderCN,
				Enabled:     true,
				Diagnostics: []report.SourceFault{{Kind: k, Path: "C:/fixture/state.json"}},
			}})
			if len(items) != 1 || !strings.Contains(items[0].Text, "Qoder CN") || !strings.Contains(items[0].Text, "C:/fixture/state.json") || seen[items[0].Text] {
				t.Fatalf("%s %s unexpected notices: %+v", locale, k, items)
			}
			seen[items[0].Text] = true
		}
	}

	m := locales.In("en")
	frozen := []report.SourceFault{{Kind: report.FaultQoderDecryption, Path: "C:/fixture/state.json"}}
	rows := []report.SourceStatus{{Agent: model.Qoder, Enabled: true, QoderRuntimeRevision: 1, Diagnostics: []report.SourceFault{{Kind: report.FaultQoderKeyMissing, Path: "C:/fixture/old.json"}}}}
	if items := sourceNotices(m, withDatabaseFaults(rows, model.Qoder, frozen, 2)); len(items) != 1 || !strings.Contains(items[0].Text, "C:/fixture/state.json") {
		t.Fatalf("frozen runtime fault did not replace stale Qoder fault: %+v", items)
	}
	rows[0].QoderRuntimeRevision = 3
	rows[0].Diagnostics = nil
	if items := sourceNotices(m, withDatabaseFaults(rows, model.Qoder, frozen, 2)); len(items) != 0 {
		t.Fatalf("later recovery did not clear stale Qoder runtime fault: %+v", items)
	}
	rows[0].Enabled = false
	if items := sourceNotices(m, withDatabaseFaults(rows, model.Qoder, frozen, 4)); len(items) != 0 {
		t.Fatalf("disabled Qoder showed runtime fault: %+v", items)
	}
}
