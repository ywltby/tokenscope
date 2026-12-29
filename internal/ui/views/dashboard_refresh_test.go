package views

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
	"github.com/ywltby/tokenscope/internal/ui/theme"
	"github.com/ywltby/tokenscope/locales"
)

func TestRollingDashboardRefreshWhileReadingLaterPages(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "logs", "test")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	var logs strings.Builder
	write := func(id int, at time.Time) {
		fmt.Fprintf(&logs, `{"type":"assistant","sessionId":"s","timestamp":"%s","requestId":"r%d","message":{"id":"m%d","model":"model-%04d","usage":{"input_tokens":10,"output_tokens":2}}}`+"\n", at.Format(time.RFC3339), id, id, id)
	}
	save := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte(logs.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(0, now.Add(-24*time.Hour+time.Second))
	for i := 1; i <= 1200; i++ {
		write(i, now.Add(time.Duration(i-1201)*time.Second))
	}
	save()
	svc := report.NewService(report.ServiceConfig{Clock: func() time.Time { return now }})
	defer svc.Close()
	hours, limit := uint32(24), 200
	spec := controller.QuerySpec{Options: report.SummaryOptions{
		DataDir: filepath.Join(root, "data"), By: aggregate.ByDay,
		Range:       timeutil.QueryRangeOptions{RollingHours: &hours},
		SourcePlans: []report.SourcePlan{{Agent: model.ClaudeCode, Root: filepath.Dir(dir)}},
	}}
	spec.Events.Limit = &limit
	c := controller.New(controller.Deps{Context: t.Context(), Query: svc, Initial: spec})
	defer c.Close()
	wait := func(done <-chan struct{}) {
		t.Helper()
		if done == nil {
			t.Fatal("no query started")
		}
		<-done
		if s := c.Snapshot(); s.SummaryError != nil || s.EventsError != nil {
			t.Fatalf("query failed: %v / %v", s.SummaryError, s.EventsError)
		}
	}
	wait(c.Refresh(controller.RefreshFilter))
	var v DashboardView
	b := &Business{Dashboard: c}
	tt := newViewTester(func(ctx *ui.Context) {
		v.details(ctx, theme.Palette(false), locales.In("en"), "en", false, c.Snapshot(), b, 820)
	}, 1280, 820)
	tt.Frame()
	tt.Scroll(310, 205, 0, 12000)
	// A completed query can precede layout by a frame. Wait for the table
	// (including its header), then let the previous bottom anchor settle.
	eventuallyFrame(t, tt, func() bool {
		table, ok := tt.AccessByRole(ui.RoleTable, "Request details")
		return ok && table.RowCount == 401
	})
	tt.Advance(time.Second / 60)
	tt.Scroll(310, 205, 0, 960)
	tt.Frame()
	// Use the actual visible row as our anchor despite platform font differences.
	var label string
	for _, n := range tt.AccessAll() {
		if n.Role == ui.RoleText && !n.Offscreen && strings.HasPrefix(n.Name, "model-") && n.Bounds.Y > 140 && n.Bounds.Y < 310 {
			label = n.Name
			break
		}
	}
	before, ok := tt.Find(label)
	if label == "" || !ok || label >= "model-1001" || label < "model-0801" {
		t.Fatalf("not reading page two: %q", label)
	}
	for range 4 {
		wait(c.LoadMore())
	}
	check := func(total uint64, first string) {
		t.Helper()
		s := c.Snapshot()
		if s.Summary.QueryID != s.Query.QueryID || s.Events.QueryID != s.Query.QueryID ||
			s.Events.Total != total || s.Summary.Totals.Requests != total || len(s.Events.Rows) != 1200 || s.Events.Rows[0].Model != first {
			t.Fatalf("summary=%d total=%d loaded=%d head=%s", s.Summary.Totals.Requests, s.Events.Total, len(s.Events.Rows), s.Events.Rows[0].Model)
		}
		tt.Frame()
		if after, visible := tt.Find(label); !visible || before.Y != after.Y {
			t.Fatalf("reading position moved: %s, %v -> %v", label, before, after)
		}
	}
	check(1201, "model-1200")
	now = now.Add(30 * time.Second)
	wait(c.NotifyClockAdvanced())
	check(1200, "model-1200")
	write(1201, now.Add(-time.Second))
	save()
	gen, changed, err := svc.CollectOnly(t.Context(), spec.Options)
	if err != nil || !changed {
		t.Fatalf("collection changed=%t err=%v", changed, err)
	}
	wait(c.NotifyUsageUpdated(gen))
	check(1201, "model-1201")
	wait(c.LoadMore())
	if s := c.Snapshot(); len(s.Events.Rows) != 1201 || s.Events.Rows[1200].Model != "model-0001" {
		t.Fatal("continuation lost the last valid request")
	}
}
