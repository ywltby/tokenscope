package views

import "github.com/ywltby/tokenscope/internal/core/report"

type cacheAction uint8

const (
	cacheIdle cacheAction = iota
	cacheRead
	cacheRefresh
	cacheRebuild
)

type cacheWork struct {
	active, pending, retry cacheAction
	done                   chan struct{}
}

func (a *Auxiliary) LoadCache() bool    { return a.requestCache(cacheRead) }
func (a *Auxiliary) RefreshUsage() bool { return a.requestCache(cacheRefresh) }
func (a *Auxiliary) Rebuild() bool      { return a.requestCache(cacheRebuild) }

func (a *Auxiliary) cacheSnapshot() (Result[report.CacheInfo], bool, cacheAction) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cache, max(a.work.active, a.work.pending) >= cacheRefresh, a.work.retry
}

// WaitForCache drains the worker after runtime cancellation. Never wait in
// the collection observer, which runs under the service's serial gate.
func (a *Auxiliary) WaitForCache() {
	a.mu.Lock()
	done := a.work.done
	a.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (a *Auxiliary) requestCache(action cacheAction) bool {
	if a.opts.ReadCache == nil || action == cacheIdle ||
		(action == cacheRefresh && a.opts.RefreshUsage == nil) || (action == cacheRebuild && a.opts.Rebuild == nil) {
		return false
	}
	a.mu.Lock()
	if a.opts.Context.Err() != nil {
		a.mu.Unlock()
		return false
	}
	if a.cache.Busy {
		// A manual request must survive even if an older read is in flight.
		// A rescan also covers any incremental refresh queued before it starts.
		a.work.pending = max(a.work.pending, action)
		a.mu.Unlock()
		return true
	}
	a.cache.Busy = true
	a.work.active, a.work.done = action, make(chan struct{})
	a.mu.Unlock()
	a.notify()
	go a.runCache(action)
	return true
}

func (a *Auxiliary) runCache(action cacheAction) {
	ctx := a.opts.Context
	for {
		var value report.CacheInfo
		err := ctx.Err()
		if err == nil && action != cacheRead {
			if action == cacheRebuild {
				err = a.opts.Rebuild(ctx)
			} else {
				err = a.opts.RefreshUsage(ctx)
			}
			// A successful collection signaled an invalidation before it
			// returned. The read that follows already covers that signal.
			a.mu.Lock()
			if err == nil && ctx.Err() == nil {
				// The explicit action succeeded even if another invalidation
				// later supersedes its counter read.
				a.cache.Err, a.work.retry = nil, cacheIdle
				if a.work.pending == cacheRead {
					a.work.pending = cacheIdle
				}
			}
			a.mu.Unlock()
		}
		retry := action
		if err == nil && ctx.Err() == nil {
			// A failed counter read must never repeat a completed rescan.
			retry = cacheRead
			value, err = a.opts.ReadCache(ctx)
		}
		a.mu.Lock()
		if ctx.Err() == nil {
			// A background count may refresh the value, but must not erase
			// the reason (and the right action) for a failed explicit retry.
			if retry != cacheRead || (a.work.retry <= cacheRead && a.work.pending == cacheIdle) {
				a.cache.Err, a.work.retry = err, cacheIdle
				if err != nil {
					a.work.retry = retry
				}
			}
			if next := a.work.pending; next != cacheIdle {
				action, a.work.active, a.work.pending = next, next, cacheIdle
				a.mu.Unlock()
				continue
			}
			if err == nil {
				a.cache.Value, a.cache.Known = value, true
				a.cache.Revision++
			}
		}
		a.cache.Busy = false
		close(a.work.done)
		a.work.active, a.work.pending, a.work.done = cacheIdle, cacheIdle, nil
		a.mu.Unlock()
		a.notify()
		return
	}
}
