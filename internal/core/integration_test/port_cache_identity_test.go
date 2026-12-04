package integration_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortCacheSourceIdentityIncludesRootAndAgent(t *testing.T) {
	t.Run("root_change_matches_refresh", func(t *testing.T) {
		root := testutil.RecycledTempDir(t)
		logs, data := filepath.Join(root, "logs"), filepath.Join(root, "owned")
		portWrite(t, filepath.Join(logs, "a", "b", "rollout-shared.jsonl"), portSlugClaude())
		s := portService(t)
		assert := func(dir, project string, refresh bool) {
			t.Helper()
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: dir}})
			opts.By, opts.Refresh = aggregate.ByProject, refresh
			got, err := s.Summary(context.Background(), opts)
			if err != nil || got.Totals.Requests != 1 || len(got.Groups) != 2 || got.Groups[0].Key != project {
				t.Fatalf("dir=%q refresh=%v got groups=%+v requests=%d err=%v", dir, refresh, got.Groups, got.Totals.Requests, err)
			}
			s.Release(got.QueryID)
		}
		assert(logs, filepath.Join("a", "b"), false)
		assert(filepath.Join(logs, "a"), "b", false)
		assert(filepath.Join(logs, "a"), "b", true)
	})
	t.Run("agent_change_reparses", func(t *testing.T) {
		root := testutil.RecycledTempDir(t)
		logs, data := filepath.Join(root, "logs"), filepath.Join(root, "owned")
		portWrite(t, filepath.Join(logs, "a", "b", "rollout-shared.jsonl"), portSlugClaude())
		s := portService(t)
		for _, app := range []model.AgentKind{model.ClaudeCode, model.Codex, model.Codex} {
			opts := portReportOptions(data, []report.SourcePlan{{Agent: app, Root: logs}})
			got, err := s.Summary(context.Background(), opts)
			if err != nil || got.Totals.Requests != 1 || len(got.Sources) != 1 || got.Sources[0].Agent != app || got.Sources[0].Stats.FilesScanned != 1 {
				t.Fatalf("app=%s summary=%+v err=%v", app, got, err)
			}
			s.Release(got.QueryID)
		}
		db, err := history.Open(context.Background(), filepath.Join(data, "history.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		claude, e1 := db.EventCountOf(context.Background(), model.ClaudeCode)
		codex, e2 := db.EventCountOf(context.Background(), model.Codex)
		files, e3 := db.SourceFiles(context.Background())
		if e1 != nil || e2 != nil || e3 != nil || claude != 1 || codex != 0 || len(files) != 2 ||
			files[0].Key.App == files[1].Key.App || files[0].Key.Path != files[1].Key.Path {
			t.Fatalf("cache relabeled an already stored fact: %d/%d %v/%v/%v files=%+v", claude, codex, e1, e2, e3, files)
		}
	})
	t.Run("warm_hit_skips_parse", func(t *testing.T) {
		ctx := context.Background()
		root := testutil.RecycledTempDir(t)
		logs, data := filepath.Join(root, "logs"), filepath.Join(root, "owned")
		portWrite(t, filepath.Join(logs, "a", "b", "rollout-shared.jsonl"), portSlugClaude())
		now := portFrozenClock
		s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return now }})
		defer s.Close()
		opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: logs}})
		var first *string
		for i := 0; i < 3; i++ {
			opts.Refresh, opts.AsOf = i == 2, now
			got, err := s.Summary(ctx, opts)
			if err != nil || got.Totals.Requests != 1 {
				t.Fatalf("round %d: %+v %v", i, got, err)
			}
			s.Release(got.QueryID)
			db, err := history.Open(ctx, filepath.Join(data, "history.db"))
			if err != nil {
				t.Fatal(err)
			}
			files, err := db.SourceFiles(ctx)
			if closeErr := db.Close(); err != nil || closeErr != nil || len(files) != 1 {
				t.Fatalf("read cache %v %v %+v", err, closeErr, files)
			}
			at := files[0].LastSuccessUTC
			if at == nil {
				t.Fatal("registered success timestamp missing")
			}
			if i == 0 {
				first = at
			}
			want := *first
			if i == 0 || i == 2 {
				want = timeutil.FormatTimestampUTC(now)
			}
			wantObservations := uint64(1)
			if i == 2 {
				wantObservations++
			}
			if *at != want || files[0].Observations != wantObservations {
				t.Fatalf("round %d success=%s observations=%d want=%s/%d (warm must skip; refresh must parse)", i, *at, files[0].Observations, want, wantObservations)
			}
			now = now.Add(time.Hour)
		}
	})
}

func TestPortFilteredCollectionDoesNotPurgeOtherSourceFiles(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	claude, codex, data := filepath.Join(root, "claude"), filepath.Join(root, "codex"), filepath.Join(root, "owned")
	for i := range 2 {
		id := fmt.Sprintf("id-%d", i)
		portWrite(t, filepath.Join(claude, "a", id+".jsonl"), portClaudeLine(id, 100, root))
		portWrite(t, filepath.Join(codex, "2026", "07", "rollout-"+id+".jsonl"),
			portCodexFixture(id, "test-model", "2026-07-11T01:00:00Z", root, 100, 10, 0, 0))
	}
	s := portService(t)
	ctx := context.Background()
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}, {Agent: model.Codex, Root: codex}})
	claudeOnly := model.ClaudeCode
	for i, filter := range []*model.AgentKind{nil, &claudeOnly, nil} {
		opts.Agent = filter
		want := uint64(4)
		if filter != nil {
			want = 2
		}
		r, err := s.Summary(ctx, opts)
		if err != nil || r.Totals.Requests != want {
			t.Fatalf("round=%d summary=%+v err=%v", i, r.Totals, err)
		}
		s.Release(r.QueryID)
		stats, err := s.CacheStats(ctx, opts)
		if err != nil || stats.Files != 4 || stats.Events != 4 {
			t.Fatalf("filtered cache purged other agent: %+v %v", stats, err)
		}
	}
}

func portSlugClaude() string {
	return "{\"type\":\"assistant\",\"timestamp\":\"2026-07-11T15:00:00Z\",\"sessionId\":\"s\",\"message\":{\"id\":\"request\",\"model\":\"test\",\"usage\":{\"input_tokens\":100,\"output_tokens\":10}}}\n"
}
