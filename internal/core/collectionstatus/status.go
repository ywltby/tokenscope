// Package collectionstatus tracks actual collection leaders, not followers
// waiting on single-flight or callers queued for the serial collection lock.
package collectionstatus

import (
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

type Trigger string

const (
	Startup Trigger = "startup"
	Manual  Trigger = "manual"
	Auto    Trigger = "auto"
)

type Phase string

const (
	Idle      Phase = "idle"
	Running   Phase = "running"
	Succeeded Phase = "succeeded"
	Failed    Phase = "failed"
)

// SourceDiagnosticsChange identifies updated discovery or runtime diagnostics
// in one data directory, independent of whether the collection changed usage.
type SourceDiagnosticsChange struct {
	DataDir  string
	Revision uint64
}

// Status is the same DTO for snapshots and observer notifications. Error is
// a display message supplied by the caller, not the logged error chain.
type Status struct {
	DataDir                 string                   `json:"-"`
	Revision                uint64                   `json:"revision"`
	RunID                   uint64                   `json:"runId"`
	Phase                   Phase                    `json:"phase"`
	Trigger                 *Trigger                 `json:"trigger"`
	LatestGeneration        *uint64                  `json:"latestGeneration"`
	Changed                 bool                     `json:"changed"`
	HasWarnings             bool                     `json:"hasWarnings"`
	LastCompletedAt         *string                  `json:"lastCompletedAt"`
	Error                   *string                  `json:"error"`
	SourceDiagnosticsChange *SourceDiagnosticsChange `json:"-"`
}

func copyPointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (s Status) clone() Status {
	s.Trigger = copyPointer(s.Trigger)
	s.LatestGeneration = copyPointer(s.LatestGeneration)
	s.LastCompletedAt = copyPointer(s.LastCompletedAt)
	s.Error = copyPointer(s.Error)
	s.SourceDiagnosticsChange = copyPointer(s.SourceDiagnosticsChange)
	return s
}

type observer struct {
	id uint64
	fn func(Status)
}

type Tracker struct {
	mu         sync.Mutex
	state      Status
	now        func() time.Time
	observerMu sync.Mutex
	observers  []observer
	nextID     uint64
}

func New() *Tracker { return NewWithClock(time.Now) }

func NewWithClock(now func() time.Time) *Tracker {
	if now == nil {
		now = time.Now
	}
	return &Tracker{state: Status{Phase: Idle}, now: now}
}

var global = New()

func Global() *Tracker { return global }

// Snapshot reads only the in-memory status. It doesn't start collection or
// open any store.
func (t *Tracker) Snapshot() Status {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.state.clone()
	if out.Phase == "" {
		out.Phase = Idle
	}
	return out
}

// RegisterObserver returns an idempotent unsubscribe function. Notifications
// hold neither tracker lock but run on the leader while it owns its external
// collection lock. Callbacks must not synchronously re-enter collection.
func (t *Tracker) RegisterObserver(fn func(Status)) func() {
	if fn == nil {
		return func() {}
	}
	t.observerMu.Lock()
	t.nextID++
	id := t.nextID
	t.observers = append(t.observers, observer{id: id, fn: fn})
	t.observerMu.Unlock()
	return sync.OnceFunc(func() {
		t.observerMu.Lock()
		t.observers = slices.DeleteFunc(t.observers, func(candidate observer) bool { return candidate.id == id })
		t.observerMu.Unlock()
	})
}

func (t *Tracker) notify(status Status) {
	t.observerMu.Lock()
	list := slices.Clone(t.observers)
	t.observerMu.Unlock()
	for _, o := range list {
		func() {
			defer func() {
				if recover() != nil {
					slog.Warn("采集状态观察者 panic（已隔离，不影响采集结果）")
				}
			}()
			o.fn(status.clone())
		}()
	}
}

// BeginRun is called only after the leader acquires the serial collection
// lock. The caller defers Close and finishes before releasing that lock.
func (t *Tracker) BeginRun(trigger Trigger) *Run {
	return t.BeginRunFor(trigger, "")
}

// BeginRunFor identifies the store even when no discovery change occurs.
func (t *Tracker) BeginRunFor(trigger Trigger, dataDir string) *Run {
	t.mu.Lock()
	t.state.DataDir = dataDir
	t.state.Revision++
	t.state.RunID++
	t.state.Phase, t.state.Trigger = Running, &trigger
	t.state.Changed, t.state.HasWarnings, t.state.Error = false, false, nil
	t.state.SourceDiagnosticsChange = nil
	s := t.state.clone()
	t.mu.Unlock()
	t.notify(s)
	return &Run{tracker: t, id: s.RunID}
}

func (t *Tracker) finish(id uint64, phase Phase, generation *uint64, changed, warnings bool, message *string, diagnostics *SourceDiagnosticsChange) {
	t.mu.Lock()
	if t.state.RunID != id || t.state.Phase != Running {
		t.mu.Unlock()
		return
	}
	now := t.now
	if now == nil {
		now = time.Now
	}
	completedAt := timeutil.FormatTimestampUTC(now())
	t.state.Revision++
	t.state.Phase = phase
	if phase == Succeeded && generation != nil {
		t.state.LatestGeneration = generation
	}
	t.state.Changed, t.state.HasWarnings = changed, warnings
	t.state.LastCompletedAt, t.state.Error = &completedAt, message
	t.state.SourceDiagnosticsChange = copyPointer(diagnostics)
	s := t.state.clone()
	t.mu.Unlock()
	t.notify(s)
}

// Run retains the ID needed to ignore a stale completion. Finishing,
// including abnormal Close, only publishes one terminal state.
type Run struct {
	tracker  *Tracker
	id       uint64
	finished atomic.Bool
}

func (r *Run) FinishSuccess(generation uint64, changed, hasWarnings bool) {
	r.FinishSuccessWithSourceDiagnostics(generation, changed, hasWarnings, nil)
}

// FinishSuccessWithSourceDiagnostics publishes a successful collection and
// optionally a new source diagnostic state, even when usage is unchanged.
func (r *Run) FinishSuccessWithSourceDiagnostics(generation uint64, changed, hasWarnings bool, diagnostics *SourceDiagnosticsChange) {
	if r.finished.CompareAndSwap(false, true) {
		r.tracker.finish(r.id, Succeeded, &generation, changed, hasWarnings, nil, diagnostics)
	}
}

func (r *Run) FinishError(message string) {
	if r.finished.CompareAndSwap(false, true) {
		r.tracker.finish(r.id, Failed, nil, false, false, &message, nil)
	}
}

func (r *Run) Close() { r.FinishError("采集线程异常退出") }
