package views

import (
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/locales"
)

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
