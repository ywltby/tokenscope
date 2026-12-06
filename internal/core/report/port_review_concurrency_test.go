package report

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortImportReviewDifferentAgentQueriesDoNotCollectConcurrently(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	tracker := collectionstatus.New()
	s := NewService(ServiceConfig{Tracker: tracker})
	defer s.Close()
	started, release := make(chan struct{}), make(chan struct{})
	var finish sync.Once
	defer finish.Do(func() { close(release) })
	var running atomic.Uint64
	unregister := tracker.RegisterObserver(func(v collectionstatus.Status) {
		if v.Phase != collectionstatus.Running {
			return
		}
		if running.Add(1) == 1 {
			close(started)
			<-release
		}
	})
	defer unregister()
	done := make(chan error, 3)
	claude, codex := model.ClaudeCode, model.Codex
	for i, agent := range []*model.AgentKind{&claude, &codex, nil} {
		o := SummaryOptions{DataDir: root, Agent: agent, SourcePlans: []SourcePlan{}}
		go func() {
			result, err := s.Summary(ctx, o)
			if err == nil {
				s.Release(result.QueryID)
			}
			done <- err
		}()
		if i == 0 {
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("first actual collector did not start")
			}
		}
	}
	for {
		s.flightMu.Lock()
		distinct := len(s.flights)
		s.flightMu.Unlock()
		if distinct == 3 || running.Load() != 1 || ctx.Err() != nil {
			break
		}
		runtime.Gosched()
	}
	if ctx.Err() != nil || running.Load() != 1 {
		t.Fatalf("different agent filters started concurrent collectors: started=%d, error=%v", running.Load(), ctx.Err())
	}
	finish.Do(func() { close(release) })
	for range 3 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("a different-agent query was never served")
		}
	}
	if running.Load() != 3 {
		t.Fatalf("different-agent requests did not execute as three independently serialized rounds: %d", running.Load())
	}
}
