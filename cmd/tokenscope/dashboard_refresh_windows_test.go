package main

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
)

// Both joining a running collection and waiting for a new one select on
// cancellation. Use that wait as a barrier before releasing the older scan.
type dashboardWaitContext struct {
	context.Context
	waiting func()
}

func (c dashboardWaitContext) Done() <-chan struct{} {
	c.waiting()
	return c.Context.Done()
}

func TestDashboardManualRefreshCoversClickDuringOlderCollection(t *testing.T) {
	waiting := make(chan struct{})
	mark := sync.OnceFunc(func() { close(waiting) })
	r, tt, _, _ := newRuntimeSourceWitness(t, func(r *businessRuntime) {
		backend := &runtimeSourceTestBackend{businessRuntime: r,
			begin: func(ctx context.Context, opts report.SummaryOptions, collect bool) (query.QueryHandle, error) {
				if collect {
					ctx = dashboardWaitContext{ctx, mark}
				}
				return r.QueryBegin(ctx, opts, collect)
			},
		}
		r.business.Dashboard.Close()
		r.business.Dashboard = controller.New(controller.Deps{Context: r.ctx, Query: backend, Initial: r.business.Initial})
	})
	awaitRuntimeSourceIdle(t, r)
	root := filepath.Join(r.paths.cfg.Root, "sources", "codebuddy-cli", "projects")
	writeRuntimeCodeBuddy(t, root, false)
	r.collectScheduled()
	awaitRuntimeSourceIdle(t, r)
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var held atomic.Bool
	unregister := r.service.Tracker().RegisterObserver(func(s collectionstatus.Status) {
		if s.Phase == collectionstatus.Succeeded && held.CompareAndSwap(false, true) {
			close(started)
			select {
			case <-release:
			case <-r.ctx.Done():
			}
		}
	})
	defer unregister()
	go func() { defer close(done); r.collectScheduled() }()
	awaitRuntimeRead(t, started)
	older := r.business.Collection().RunID
	// Change an existing file. Discovery and the collection key are identical.
	writeRuntimeCodeBuddy(t, root, true)
	clickRuntimeSourceWitness(t, tt, "Refresh")
	awaitRuntimeRead(t, waiting)
	finish()
	awaitRuntimeRead(t, done)
	awaitRuntimeSourceCondition(t, "manual refresh finished", func() bool {
		d := r.business.Dashboard.Snapshot()
		return !d.Busy && !d.RefreshPending
	})
	awaitRuntimeSourceIdle(t, r)
	now, d := r.business.Collection(), r.business.Dashboard.Snapshot()
	if now.RunID <= older || now.Phase != collectionstatus.Succeeded || now.Trigger == nil || *now.Trigger != report.Manual ||
		d.SummaryError != nil || d.EventsError != nil || d.Summary.Totals.Requests != 7 {
		t.Fatalf("one click after run %d: %+v, %d requests, errors %v / %v", older, now, d.Summary.Totals.Requests, d.SummaryError, d.EventsError)
	}
}
