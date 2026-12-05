package integration_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortRebuildMatchesEffectiveSourcesAndKeepsFactsOnConflicts(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ctx := context.Background()
	data, c, x := filepath.Join(root, "owned"), filepath.Join(root, "claude"), filepath.Join(root, "codex")
	portWrite(t, filepath.Join(c, "project", "c.jsonl"), portClaudeLine("one", 10, root)+portClaudeLine("two", 20, root))
	portWrite(t, filepath.Join(x, "2026", "07", "rollout-log.jsonl"), portCodexFixture("codex", "unpriced-codex", "2026-07-17T02:00:00Z", root, 300, 10, 0, 0))
	s := portService(t)
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: c}, {Agent: model.Codex, Root: x}})
	before, err := s.Summary(ctx, opts)
	if err != nil || before.Totals.Requests != 3 || len(before.Sources) != 2 {
		t.Fatalf("before=%+v %v", before, err)
	}
	s.Release(before.QueryID)
	stats, err := s.RebuildCache(ctx, opts)
	if err != nil || stats.Events != 3 || stats.Files != 2 {
		t.Fatalf("rebuild=%+v %v", stats, err)
	}
	after, err := s.Summary(ctx, opts)
	if err != nil || !reflect.DeepEqual(before.Totals, after.Totals) || len(after.Sources) != 2 ||
		before.Sources[0].Agent != after.Sources[0].Agent || before.Sources[1].Agent != after.Sources[1].Agent {
		t.Fatalf("rebuild changed totals or source agents: before=%+v after=%+v err=%v", before, after, err)
	}
	s.Release(after.QueryID)
	// Insert an otherwise valid new record at the contested root. Keeping old
	// totals is no substitute for proving that neither claimant parsed it.
	portWrite(t, filepath.Join(c, "project", "new.jsonl"), portClaudeLine("new", 900, root))
	overlap := opts
	overlap.SourcePlans = nil
	overlap.Discovery = &discovery.Context{Home: root, DefaultRoots: map[model.AgentKind][]string{
		model.ClaudeCode: {c}, model.Codex: {c},
	}}
	info, err := s.RebuildCache(ctx, overlap)
	if err != nil || info.Events != 3 {
		t.Fatalf("quarantined rebuild changed facts: %+v %v", info, err)
	}
	bad, err := s.Summary(ctx, overlap)
	if err != nil || bad.Totals.Requests != 3 || len(bad.Warnings) != 1 || len(bad.Sources) != 0 ||
		!strings.Contains(bad.Warnings[0], "跨应用来源根重叠") || !strings.Contains(bad.Warnings[0], c) {
		t.Fatalf("overlap warning or retained facts missing: requests=%d sources=%+v warnings=%v err=%v", bad.Totals.Requests, bad.Sources, bad.Warnings, err)
	}
	s.Release(bad.QueryID)
	rows, err := report.SourceStatuses(ctx, overlap)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, item := range rows {
		if item.Agent != model.ClaudeCode && item.Agent != model.Codex {
			continue
		}
		if item.State != "conflict" || item.Files != 0 || len(item.Diagnostics) != 1 ||
			item.Diagnostics[0].Kind != report.FaultRootConflict || item.Diagnostics[0].Path != c || item.Diagnostics[0].Peer != c {
			t.Fatalf("source status disagrees with collector warning: %+v", item)
		}
		found++
	}
	if found != 2 {
		t.Fatalf("expected two excluded owners, got %d", found)
	}
	for _, app := range []model.AgentKind{model.Codex, model.WorkBuddy} {
		filtered := overlap
		filtered.Agent = &app
		handle, err := s.QueryBegin(ctx, filtered, false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.QuerySummary(ctx, handle.QueryID)
		s.Release(handle.QueryID)
		want := uint64(0)
		if app == model.Codex {
			want = 1
		}
		if err != nil || got.Totals.Requests != want || !reflect.DeepEqual(got.Warnings, bad.Warnings) {
			t.Fatalf("agent=%s requests=%d global warning=%v err=%v", app, got.Totals.Requests, got.Warnings, err)
		}
	}
	badPath := filepath.Join(root, "not-a-database")
	if err := os.Mkdir(badPath, 0700); err != nil {
		t.Fatal(err)
	}
	broken := opts
	broken.HistoryPath = badPath
	if _, err := s.RebuildCache(ctx, broken); err == nil {
		t.Fatal("directory history path was accepted")
	}
	afterFail, err := s.CacheStats(ctx, opts)
	if err != nil || afterFail != info {
		t.Fatalf("failed rebuild purged valid history: %+v vs %+v: %v", afterFail, info, err)
	}

	withoutPeer := overlap
	withoutPeer.Settings.Sources.Codex = &settings.SourceConfig{Enabled: false, AutoDiscover: true}
	afterDisable, err := s.RebuildCache(ctx, withoutPeer)
	if err != nil || afterDisable.Events != 4 {
		t.Fatalf("disabled peer should neither conflict nor erase old Codex history: %+v %v", afterDisable, err)
	}
	recovered, err := s.Summary(ctx, withoutPeer)
	if err != nil || recovered.Totals.Requests != 4 || len(recovered.Warnings) != 0 ||
		recovered.Totals.Tokens.Input.String() != "1230" {
		t.Fatalf("healthy source did not read known-valid file after overlap ended: requests=%d warnings=%v err=%v", recovered.Totals.Requests, recovered.Warnings, err)
	}
	s.Release(recovered.QueryID)
}

func TestPortRealCollectionNotifiesSharedTrackerAndPersists(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	c, data := filepath.Join(root, "claude"), filepath.Join(root, "owned")
	for i := range 300 {
		id := fmt.Sprintf("source-%03d", i)
		portWrite(t, filepath.Join(c, "project", id+".jsonl"), portClaudeLine(id, 10, root))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tracker := collectionstatus.New()
	service := report.NewService(report.ServiceConfig{Tracker: tracker})
	defer service.Close()
	started, resume := make(chan struct{}), make(chan struct{})
	unregister := tracker.RegisterObserver(func(s collectionstatus.Status) {
		if s.Phase == collectionstatus.Running {
			close(started)
			<-resume
		}
	})
	defer unregister()
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: c}})
	result := make(chan error, 1)
	go func() {
		got, err := service.Summary(ctx, opts)
		if err == nil && got.Totals.Requests != 300 {
			err = fmt.Errorf("collection requests=%d want 300", got.Totals.Requests)
		}
		if got.QueryID != "" && !service.Release(got.QueryID) {
			err = errors.Join(err, errors.New("release failed"))
		}
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		close(resume)
		t.Fatalf("genuine collector never entered shared running state: %v", err)
	case <-ctx.Done():
		close(resume)
		t.Fatal(ctx.Err())
	}
	state := tracker.Snapshot()
	close(resume)
	if state.Phase != collectionstatus.Running || state.RunID == 0 {
		t.Fatalf("running status=%+v", state)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if state := tracker.Snapshot(); state.Phase != collectionstatus.Succeeded || !state.Changed || state.LatestGeneration == nil {
		t.Fatalf("completed status=%+v", state)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := history.Open(ctx, filepath.Join(data, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n, err := db.EventCountOf(ctx, model.ClaudeCode)
	if err != nil || n != 300 {
		t.Fatalf("tracked collector did not persist all: %d %v", n, err)
	}
}

// A root can remain unselected while its conflict changes. The recent
// collection key must represent the warning input, not only parse eligibility.
func TestPortCachedRootConflictWarningsFollowEffectiveSettings(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	shared := filepath.Join(root, "shared")
	codex, work := filepath.Join(shared, "codex-prior-peer"), filepath.Join(shared, "workbuddy-peer")
	for _, dir := range []string{codex, work} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	opts := portReportOptions(filepath.Join(root, "owned"), nil)
	opts.Discovery = &discovery.Context{Home: root, DefaultRoots: map[model.AgentKind][]string{
		model.ClaudeCode: {shared}, model.Codex: {codex}, model.WorkBuddy: {work},
	}}
	s := portService(t)
	ctx := context.Background()
	summarize := func(options report.SummaryOptions, collect bool) report.SummaryReport {
		t.Helper()
		h, err := s.QueryBegin(ctx, options, collect)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Release(h.QueryID)
		got, err := s.QuerySummary(ctx, h.QueryID)
		if err != nil || got.Totals.Requests != 0 || len(got.Sources) != 0 {
			t.Fatalf("conflicted roots parsed or exposed: %+v %v", got, err)
		}
		return got
	}
	cold := summarize(opts, true)
	firstRev := s.Tracker().Snapshot().Revision
	if len(cold.Warnings) != 2 ||
		!strings.Contains(strings.Join(cold.Warnings, " "), codex) || !strings.Contains(strings.Join(cold.Warnings, " "), work) {
		t.Fatalf("both initial conflict warnings expected: %v", cold.Warnings)
	}
	if again := summarize(opts, false); !reflect.DeepEqual(again.Warnings, cold.Warnings) || s.Tracker().Snapshot().Revision != firstRev {
		t.Fatal("unchanged scope did not reuse recent warnings")
	}
	without := opts
	without.Settings.Sources.Codex = &settings.SourceConfig{Enabled: false, AutoDiscover: true}
	removed := summarize(without, false)
	if len(removed.Warnings) != 1 || strings.Contains(removed.Warnings[0], codex) || !strings.Contains(removed.Warnings[0], work) {
		t.Fatalf("disabled claimant survived in fresh query: %v", removed.Warnings)
	}
	secondRev := s.Tracker().Snapshot().Revision
	if secondRev <= firstRev {
		t.Fatal("changed conflict did not invalidate its collection context")
	}
	if again := summarize(without, false); !reflect.DeepEqual(again.Warnings, removed.Warnings) || s.Tracker().Snapshot().Revision != secondRev {
		t.Fatal("unchanged disabled scope did not reuse recent warnings")
	}
}
