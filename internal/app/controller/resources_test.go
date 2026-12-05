package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/report"
)

type resourceReply[T any] struct {
	value T
	err   error
}

type resourceReads[T any] chan chan resourceReply[T]

func (reads resourceReads[T]) read(ctx context.Context) (value T, err error) {
	reply := make(chan resourceReply[T], 1)
	select {
	case reads <- reply:
	case <-ctx.Done():
		return value, ctx.Err()
	}
	select {
	case result := <-reply:
		return result.value, result.err
	case <-ctx.Done():
		return value, ctx.Err()
	}
}

func resourceWait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for resource operation")
		var zero T
		return zero
	}
}

func resourceNoCall[T any](t *testing.T, reads resourceReads[T]) {
	t.Helper()
	select {
	case <-reads:
		t.Fatal("unexpected resource operation")
	default:
	}
}

type resourceProbe struct {
	prices  resourceReads[pricing.PricingStatus]
	dev     resourceReads[modelsdev.SyncReport]
	router  resourceReads[openrouter.SyncReport]
	sources resourceReads[[]report.SourceStatus]
}

func resourcesFor(t *testing.T) (*Resources, resourceProbe) {
	t.Helper()
	p := resourceProbe{
		make(resourceReads[pricing.PricingStatus], 8),
		make(resourceReads[modelsdev.SyncReport], 8),
		make(resourceReads[openrouter.SyncReport], 8),
		make(resourceReads[[]report.SourceStatus], 8),
	}
	var resources *Resources
	resources = NewResources(ResourcesDeps{
		Context:           t.Context(),
		ReadPricingStatus: p.prices.read,
		SyncModelsDev:     p.dev.read,
		SyncOpenRouter:    p.router.read,
		ReadSourceStatus:  p.sources.read,
		Invalidate: func() {
			// Snapshot is safe from the native invalidation callback.
			_ = resources.PricingSnapshot()
			_ = resources.SourceSnapshot()
		},
	})
	return resources, p
}

func TestResourcesPartialSyncExposesActionableRetry(t *testing.T) {
	r, p := resourcesFor(t)
	firstRead := r.ReadPricingStatus()
	resourceWait(t, p.prices) <- resourceReply[pricing.PricingStatus]{value: pricing.PricingStatus{NeedsSync: true}}
	resourceWait(t, firstRead)

	done := r.SyncPricing()
	if joined := r.SyncPricing(); joined != done {
		t.Fatal("duplicate sync must join the current operation")
	}
	resourceWait(t, p.dev) <- resourceReply[modelsdev.SyncReport]{value: modelsdev.SyncReport{Count: 2}}
	routerErr := errors.New("OpenRouter endpoint fixture unavailable")
	resourceWait(t, p.router) <- resourceReply[openrouter.SyncReport]{err: routerErr}
	resourceWait(t, p.prices) <- resourceReply[pricing.PricingStatus]{value: pricing.PricingStatus{HasAnyPricing: true, ModelsDevAvailable: true}}
	resourceWait(t, done)
	got := r.PricingSnapshot()
	if got.Status == nil || got.Status.NeedsSync || !got.SyncPartiallyFailed() ||
		len(got.SyncOutcomes) != 2 || got.SyncOutcomes[0].Source != "models.dev" ||
		got.SyncOutcomes[0].Err != nil || got.SyncOutcomes[0].Count != 2 ||
		got.SyncOutcomes[1].Source != "OpenRouter" || !errors.Is(got.SyncOutcomes[1].Err, routerErr) {
		t.Fatalf("usable main source and actionable backup-source failure must coexist: %+v", got)
	}

	retry := r.SyncPricing()
	if got := r.PricingSnapshot(); !got.Syncing || !errors.Is(got.SyncOutcomes[1].Err, routerErr) {
		t.Fatalf("a sync retry must not prematurely erase its previous failure: %+v", got)
	}
	resourceWait(t, p.dev) <- resourceReply[modelsdev.SyncReport]{value: modelsdev.SyncReport{Count: 2}}
	resourceWait(t, p.router) <- resourceReply[openrouter.SyncReport]{value: openrouter.SyncReport{Count: 5}}
	resourceWait(t, p.prices) <- resourceReply[pricing.PricingStatus]{value: pricing.PricingStatus{HasAnyPricing: true, ModelsDevAvailable: true, OpenRouterAvailable: true}}
	resourceWait(t, retry)
	got = r.PricingSnapshot()
	if got.Syncing || got.SyncPartiallyFailed() || got.SyncOutcomes[1].Err != nil || got.SyncOutcomes[1].Count != 5 {
		t.Fatalf("successful dual-source retry must clear the failure: %+v", got)
	}
	resourceNoCall(t, p.dev)
	resourceNoCall(t, p.router)
}

func TestResourcesPricingReadRetryDoesNotSync(t *testing.T) {
	r, p := resourcesFor(t)
	first := r.ReadPricingStatus()
	readErr := errors.New("pricing status fixture unavailable")
	resourceWait(t, p.prices) <- resourceReply[pricing.PricingStatus]{err: readErr}
	resourceWait(t, first)
	got := r.PricingSnapshot()
	if !errors.Is(got.ReadError, readErr) || got.Status != nil || got.SyncPartiallyFailed() {
		t.Fatalf("unknown state can't claim partial sync success: %+v", got)
	}

	retry := r.ReadPricingStatus()
	if joined := r.ReadPricingStatus(); joined != retry {
		t.Fatal("duplicate pricing status retry must join, not add a round")
	}
	resourceWait(t, p.prices) <- resourceReply[pricing.PricingStatus]{
		value: pricing.PricingStatus{NeedsSync: true, HasAnyPricing: true, ExternalValidCount: 3},
	}
	resourceWait(t, retry)
	got = r.PricingSnapshot()
	if got.ReadError != nil || got.Status == nil || !got.Status.NeedsSync || !got.Status.HasAnyPricing {
		t.Fatalf("main-source sync requirement must remain distinct from existing external prices: %+v", got)
	}
	resourceNoCall(t, p.prices)
	resourceNoCall(t, p.dev)
	resourceNoCall(t, p.router)
	resourceNoCall(t, p.sources)
}

func TestResourcesPricingChangeQueuesOneReadAfterInflightStatus(t *testing.T) {
	r, p := resourcesFor(t)
	statusRead := r.ReadPricingStatus()
	staleReply := resourceWait(t, p.prices)
	for range 3 {
		if r.PricingChanged() != statusRead {
			t.Fatal("pricing change must queue a follow-up in the same flight")
		}
	}
	staleReply <- resourceReply[pricing.PricingStatus]{value: pricing.PricingStatus{NeedsSync: true}}
	freshReply := resourceWait(t, p.prices)
	freshReply <- resourceReply[pricing.PricingStatus]{value: pricing.PricingStatus{ModelsDevAvailable: true}}
	resourceWait(t, statusRead)
	if got := r.PricingSnapshot(); got.Status == nil || got.Status.NeedsSync || !got.Status.ModelsDevAvailable {
		t.Fatalf("stale status overwrote newer state: %+v", got)
	}
	resourceNoCall(t, p.prices)
}

func TestResourcesSourceStatusFailureAndRefreshAreIndependent(t *testing.T) {
	r, p := resourcesFor(t)
	prices := r.ReadPricingStatus()
	resourceWait(t, p.prices) <- resourceReply[pricing.PricingStatus]{value: pricing.PricingStatus{ModelsDevAvailable: true}}
	resourceWait(t, prices)
	sourceRead := r.ReadSourceStatus()
	sourceErr := errors.New("directory status fixture unavailable")
	resourceWait(t, p.sources) <- resourceReply[[]report.SourceStatus]{err: sourceErr}
	resourceWait(t, sourceRead)
	if got := r.SourceSnapshot(); !errors.Is(got.ReadError, sourceErr) || len(got.Rows) != 0 {
		t.Fatalf("initial directory status error must surface independently: %+v", got)
	}
	retry := r.ReadSourceStatus()
	resourceWait(t, p.sources) <- resourceReply[[]report.SourceStatus]{
		value: []report.SourceStatus{{Agent: model.Codex, State: "missing", Diagnostics: []report.SourceFault{{Kind: report.FaultMissing}}}},
	}
	resourceWait(t, retry)
	got := r.SourceSnapshot()
	if got.ReadError != nil || len(got.Rows) != 1 || got.Rows[0].State != "missing" {
		t.Fatalf("retry must expose the recovered directory status: %+v", got)
	}
	got.Rows[0].Diagnostics[0].Kind = report.FaultFileConflict
	if r.SourceSnapshot().Rows[0].Diagnostics[0].Kind != report.FaultMissing {
		t.Fatal("native rendering must not be able to mutate retained status")
	}
	refresh := r.ReadSourceStatus()
	resourceWait(t, p.sources) <- resourceReply[[]report.SourceStatus]{
		value: []report.SourceStatus{{Agent: model.Codex, State: "ready", Files: 4}},
	}
	resourceWait(t, refresh)
	got = r.SourceSnapshot()
	if got.ReadError != nil || len(got.Rows) != 1 || got.Rows[0].State != "ready" || len(got.Rows[0].Diagnostics) != 0 {
		t.Fatalf("manual status refresh must replace the old missing notice: %+v", got)
	}
	if got := r.PricingSnapshot(); got.Status == nil || !got.Status.ModelsDevAvailable {
		t.Fatalf("source retry/refresh disturbed another resource: %+v", got)
	}
	resourceNoCall(t, p.prices)
	resourceNoCall(t, p.dev)
	resourceNoCall(t, p.router)
}
