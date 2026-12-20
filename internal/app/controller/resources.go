package controller

import (
	"context"
	"slices"
	"sync"

	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/report"
)

// ResourcesDeps provides the business-ready read and synchronization
// operations. Invalidate must be safe off the UI thread and may read snapshots.
type ResourcesDeps struct {
	Context           context.Context
	PricingContext    func(context.Context) (context.Context, error)
	ReadPricingStatus func(context.Context) (pricing.PricingStatus, error)
	SyncModelsDev     func(context.Context) (modelsdev.SyncReport, error)
	SyncOpenRouter    func(context.Context) (openrouter.SyncReport, error)
	ReadSourceStatus  func(context.Context) ([]report.SourceStatus, error)
	Invalidate        func()
}

type PriceSyncOutcome struct {
	Source   string
	Count    uint64
	Path     string
	SyncedAt string
	Err      error
}

type PricingSnapshot struct {
	Status       *pricing.PricingStatus
	Loading      bool
	ReadError    error
	Syncing      bool
	SyncOutcomes []PriceSyncOutcome
	SyncRevision uint64
}

// SyncPartiallyFailed is true only when a sync error accompanies known,
// usable pricing. Unknown or entirely unavailable pricing is not partial success.
func (s PricingSnapshot) SyncPartiallyFailed() bool {
	if s.Status == nil || !s.Status.HasAnyPricing {
		return false
	}
	for _, result := range s.SyncOutcomes {
		if result.Err != nil {
			return true
		}
	}
	return false
}

type SourceSnapshot struct {
	Rows      []report.SourceStatus
	Loading   bool
	ReadError error
}

type resourceFlight struct {
	done  chan struct{}
	again bool
}

// Resources retains separately loaded view data. None of the read/retry
// operations clears or rebuilds a usage query or writes user preferences.
type Resources struct {
	deps ResourcesDeps
	mu   sync.Mutex

	pricingRead   resourceFlight
	pricingStatus *pricing.PricingStatus
	pricingErr    error
	syncDone      chan struct{}
	syncOutcomes  []PriceSyncOutcome
	syncRevision  uint64

	sourceRead resourceFlight
	sourceRows []report.SourceStatus
	sourceErr  error
}

func NewResources(deps ResourcesDeps) *Resources {
	if deps.Context == nil {
		deps.Context = context.Background()
	}
	if deps.ReadPricingStatus == nil || deps.SyncModelsDev == nil || deps.SyncOpenRouter == nil || deps.ReadSourceStatus == nil {
		panic("controller: resource operations are required")
	}
	return &Resources{deps: deps}
}

func (c *Resources) PricingSnapshot() PricingSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := PricingSnapshot{
		Loading: c.pricingRead.done != nil, ReadError: c.pricingErr, Syncing: c.syncDone != nil,
		SyncOutcomes: slices.Clone(c.syncOutcomes), SyncRevision: c.syncRevision,
	}
	if c.pricingStatus != nil {
		status := clonePricingStatus(*c.pricingStatus)
		out.Status = &status
	}
	return out
}

func (c *Resources) SourceSnapshot() SourceSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return SourceSnapshot{Rows: cloneSourceRows(c.sourceRows), Loading: c.sourceRead.done != nil, ReadError: c.sourceErr}
}

// ReadPricingStatus only reads local state. Repeated clicks share the active read.
func (c *Resources) ReadPricingStatus() <-chan struct{} { return c.readPricing(false) }

// PricingChanged requests a fresh status read after a local or external price
// update. A change signaled during a read queues one more read to avoid
// publishing the status from before the update.
func (c *Resources) PricingChanged() <-chan struct{} { return c.readPricing(true) }

func (c *Resources) readPricing(changed bool) <-chan struct{} {
	return startResourceRead(c, &c.pricingRead, changed, c.deps.ReadPricingStatus,
		func(status pricing.PricingStatus, err error) {
			c.pricingErr = err
			if err != nil {
				c.pricingStatus = nil
			} else {
				copied := clonePricingStatus(status)
				c.pricingStatus = &copied
			}
		})
}

// ReadSourceStatus is used for both explicit retry and a manual dashboard
// refresh. A read error leaves the last known source rows as stale evidence.
func (c *Resources) ReadSourceStatus() <-chan struct{} {
	return startResourceRead(c, &c.sourceRead, true, c.deps.ReadSourceStatus,
		func(rows []report.SourceStatus, err error) {
			c.sourceErr = err
			if err == nil {
				c.sourceRows = cloneSourceRows(rows)
			}
		})
}

// SyncPricing is the dual-source manual sync/retry action. It runs both sources
// regardless of a single-source failure and rereads local status on both paths.
func (c *Resources) SyncPricing() <-chan struct{} {
	c.mu.Lock()
	if c.syncDone != nil {
		done := c.syncDone
		c.mu.Unlock()
		return done
	}
	done := make(chan struct{})
	if c.deps.Context.Err() != nil {
		close(done)
		c.mu.Unlock()
		return done
	}
	c.syncDone = done
	c.mu.Unlock()
	c.invalidateResources()
	go c.syncPricing(done)
	return done
}

func (c *Resources) syncPricing(done chan struct{}) {
	defer close(done)
	ctx := c.deps.Context
	var outcomes []PriceSyncOutcome
	var setupErr error
	if ctx.Err() == nil && c.deps.PricingContext != nil {
		var prepared context.Context
		prepared, setupErr = c.deps.PricingContext(ctx)
		if setupErr == nil {
			ctx = prepared
		}
	}
	if setupErr != nil {
		outcomes = []PriceSyncOutcome{{Source: "models.dev", Err: setupErr}, {Source: "OpenRouter", Err: setupErr}}
	} else if ctx.Err() == nil {
		dev, devErr := c.deps.SyncModelsDev(ctx)
		if ctx.Err() == nil {
			router, routerErr := c.deps.SyncOpenRouter(ctx)
			outcomes = []PriceSyncOutcome{
				{"models.dev", dev.Count, dev.Path, dev.SyncedAt, devErr},
				{"OpenRouter", router.Count, router.Path, router.SyncedAt, routerErr},
			}
			<-c.PricingChanged()
		}
	}
	c.mu.Lock()
	if ctx.Err() == nil {
		c.syncOutcomes = outcomes
		for _, out := range outcomes {
			if out.Err == nil {
				c.syncRevision++
				break
			}
		}
	}
	c.syncDone = nil
	c.mu.Unlock()
	c.invalidateResources()
}

func startResourceRead[T any](c *Resources, flight *resourceFlight, again bool,
	read func(context.Context) (T, error), apply func(T, error),
) <-chan struct{} {
	c.mu.Lock()
	if flight.done != nil {
		flight.again = flight.again || again
		done := flight.done
		c.mu.Unlock()
		return done
	}
	done := make(chan struct{})
	ctx := c.deps.Context
	if ctx.Err() != nil {
		close(done)
		c.mu.Unlock()
		return done
	}
	flight.done = done
	c.mu.Unlock()
	c.invalidateResources()
	go func() {
		defer close(done)
		for {
			var value T
			err := ctx.Err()
			if err == nil {
				value, err = read(ctx)
			}
			c.mu.Lock()
			pending := flight.again && ctx.Err() == nil
			flight.again = false
			if !pending {
				if ctx.Err() == nil {
					apply(value, err)
				}
				flight.done = nil
			}
			c.mu.Unlock()
			if !pending {
				c.invalidateResources()
				return
			}
		}
	}()
	return done
}

func (c *Resources) invalidateResources() {
	if c.deps.Invalidate != nil && c.deps.Context.Err() == nil {
		c.deps.Invalidate()
	}
}

func clonePricingStatus(status pricing.PricingStatus) pricing.PricingStatus {
	status.Warnings = slices.Clone(status.Warnings)
	if status.ModelsDevSyncedAt != nil {
		stamp := *status.ModelsDevSyncedAt
		status.ModelsDevSyncedAt = &stamp
	}
	return status
}

func cloneSourceRows(rows []report.SourceStatus) []report.SourceStatus {
	copyRows := slices.Clone(rows)
	for i := range copyRows {
		copyRows[i].Diagnostics = slices.Clone(copyRows[i].Diagnostics)
	}
	return copyRows
}
