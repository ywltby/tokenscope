package e2e

import (
	"context"
	"sync"
	"time"
)

// A scene's active budget is paused during independent subcases and after its
// own processes stop. Its context stays live for any parent sessions during
// the pause and always inherits cancellation from the suite.
type sceneBudget struct {
	parent     context.Context
	ctx        context.Context
	cancel     context.CancelCauseFunc
	mu         sync.Mutex
	timer      *time.Timer
	deadline   time.Time
	left       time.Duration
	generation uint64
}

func startSceneBudget(parent context.Context, limit time.Duration) *sceneBudget {
	ctx, cancel := context.WithCancelCause(parent)
	b := &sceneBudget{parent: parent, ctx: ctx, cancel: cancel, left: limit}
	if limit > 0 {
		b.resume()
	}
	return b
}

func (b *sceneBudget) resume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer != nil || b.ctx.Err() != nil || b.left <= 0 {
		return
	}
	b.deadline = time.Now().Add(b.left)
	b.generation++
	generation := b.generation
	b.timer = time.AfterFunc(b.left, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if generation == b.generation {
			b.cancel(context.DeadlineExceeded)
		}
	})
}

func (b *sceneBudget) pause() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer == nil {
		return
	}
	b.generation++
	b.timer.Stop()
	b.timer = nil
	b.left = time.Until(b.deadline)
	// A callback scheduled by an expired timer need not have run yet.
	if b.left <= 0 {
		b.cancel(context.DeadlineExceeded)
	}
}
