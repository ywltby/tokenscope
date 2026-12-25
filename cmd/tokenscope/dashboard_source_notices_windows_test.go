package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

func disableDashboardSource(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Data sources")
	toggle, ok := tt.AccessByRole(ui.RoleSwitch, name)
	if !ok {
		t.Fatalf("missing switch for %s", name)
	}
	tt.ClickAt(toggle.Bounds.X+toggle.Bounds.W/2, toggle.Bounds.Y+toggle.Bounds.H/2)
	tt.Frame()
}

func checkDashboardNoticePage(t *testing.T, r *businessRuntime, before controller.Dashboard) {
	t.Helper()
	after := r.business.Dashboard.Snapshot()
	if len(before.Events.Rows) != 4 || len(after.Events.Rows) != 4 || before.Query.QueryID != after.Query.QueryID ||
		before.Query.Generation != after.Query.Generation || before.Events.Rows[3].Cursor != after.Events.Rows[3].Cursor ||
		!slices.Equal(before.Summary.Warnings, after.Summary.Warnings) {
		t.Fatalf("diagnostic change replaced the page, cursor or frozen warnings: %+v -> %+v", before.Query, after.Query)
	}
	awaitRuntimeRead(t, r.business.Dashboard.LoadMore())
	last := r.business.Dashboard.Snapshot()
	if last.EventsError != nil || last.Events.QueryID != before.Query.QueryID || len(last.Events.Rows) != 6 {
		t.Fatalf("could not continue original query: %+v / %v", last.Query, last.EventsError)
	}
}

func checkDashboardAfterDisable(t *testing.T, r *businessRuntime, tt *ui.Tester, before controller.Dashboard, app string, want uint64) {
	t.Helper()
	awaitRuntimeSourceCondition(t, "dashboard refreshed for enabled sources", func() bool {
		tt.Frame()
		d := r.business.Dashboard.Snapshot()
		return !d.Busy && !d.RefreshPending && d.Query.QueryID != "" && d.Query.QueryID != before.Query.QueryID
	})
	d := r.business.Dashboard.Snapshot()
	if _, ok := tt.AccessByRole(ui.RoleRadio, app); ok || d.EventsError != nil || d.SummaryError != nil ||
		d.Events.Total != want || d.Summary.Totals.Requests != want || len(d.Events.Rows) != int(min(2, want)) || d.Query.Generation != before.Query.Generation {
		t.Fatalf("unexpected results after disabling %s: query=%+v, total=%d, events=%+v", app, d.Query, d.Summary.Totals.Requests, d.Events)
	}
	if want > 2 {
		awaitRuntimeRead(t, r.business.Dashboard.LoadMore())
		next := r.business.Dashboard.Snapshot()
		if next.Events.QueryID != d.Query.QueryID || len(next.Events.Rows) != 4 || next.Events.Rows[3].Cursor == before.Events.Rows[3].Cursor {
			t.Fatal("pagination reused an obsolete cursor")
		}
	}
}

func TestDashboardDisablingZCodeClearsBusyBeforeNextTick(t *testing.T) {
	r, tt, path, _ := newRuntimeSourceWitness(t)
	held := busyRuntimeSource(t, r, tt, path)
	awaitRuntimeRead(t, r.business.Dashboard.LoadMore())
	paged := r.business.Dashboard.Snapshot()
	releaseRuntimeSource(t, held)
	disableDashboardSource(t, tt, "ZCode")
	awaitRuntimeSourceCondition(t, "ZCode disabled", func() bool {
		row := runtimeZCodeStatus(r)
		return row.Agent == model.ZCode && !row.Enabled && !hasRuntimeBusyFault(row)
	})
	assertRuntimeBusyNotice(t, tt, false)
	clickRuntimeSourceWitness(t, tt, "Summary")
	assertRuntimeBusyNotice(t, tt, false)
	checkDashboardAfterDisable(t, r, tt, paged, "ZCode", 0)
}

func TestDashboardCrossAppConflictUsesLiveRows(t *testing.T) {
	for _, mode := range []string{"switch", "scheduled"} {
		t.Run(mode, func(t *testing.T) {
			r, tt, _, _ := newRuntimeSourceWitness(t, func(r *businessRuntime) {
				root := filepath.Join(r.paths.cfg.Root, "sources", "shared", "projects")
				if err := os.MkdirAll(root, 0700); err != nil {
					t.Fatal(err)
				}
				if err := r.saveSettings(func(s *settings.Settings) error {
					cfg := settings.DefaultSourceConfig()
					cfg.AdditionalPaths = []settings.AdditionalSourcePath{{Path: root, Enabled: true}}
					s.Sources.Claude = &cfg
					s.Sources.CodeBuddyCLI = &cfg
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			awaitRuntimeRead(t, r.business.Resources.ReadSourceStatus())
			refreshRuntimeSourceWitness(t, r)
			awaitRuntimeRead(t, r.business.Dashboard.LoadMore())
			paged := r.business.Dashboard.Snapshot()
			if !strings.Contains(strings.Join(paged.Summary.Warnings, " "), "跨应用来源根重叠") {
				t.Fatalf("test needs a frozen cross-app warning: %v", paged.Summary.Warnings)
			}
			check := func(want bool) {
				t.Helper()
				awaitRuntimeSourceIdle(t, r)
				tt.Frame()
				if _, ok := tt.Find("Expand notices"); ok {
					clickRuntimeSourceWitness(t, tt, "Expand notices")
				}
				text := strings.Join(tt.Texts(), "\n")
				if strings.Contains(text, "跨应用来源根重叠") || strings.Contains(text, "Claude Code source roots conflict") != want ||
					strings.Contains(text, "CodeBuddy CLI source roots conflict") != want {
					t.Errorf("wanted only current localized conflicts (active %t), got %s", want, text)
				}
			}
			check(true)
			if mode == "switch" {
				disableDashboardSource(t, tt, "Claude Code")
			} else {
				if err := r.saveSettings(func(s *settings.Settings) error { s.Sources.Claude = nil; return nil }); err != nil {
					t.Fatal(err)
				}
				r.collectScheduled()
			}
			awaitRuntimeSourceCondition(t, "CodeBuddy root is usable", func() bool {
				for _, row := range r.business.Resources.SourceSnapshot().Rows {
					if row.Agent == model.CodeBuddyCLI {
						return row.State == "empty" && len(row.Diagnostics) == 0
					}
				}
				return false
			})
			if mode == "switch" {
				clickRuntimeSourceWitness(t, tt, "Summary")
			}
			check(false)
			if mode == "switch" {
				checkDashboardAfterDisable(t, r, tt, paged, "Claude Code", 6)
			} else {
				checkDashboardNoticePage(t, r, paged)
			}
		})
	}
}
