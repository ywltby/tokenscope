package views

import (
	"cmp"
	"context"
	"slices"
	"sync"

	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/report"
)

type AuxiliaryOptions struct {
	Context              context.Context
	Invalidate           func()
	ReadCache, Rebuild   func(context.Context) (report.CacheInfo, error)
	ReadPaths            func(context.Context) ([]SourcePath, error)
	ReadPriceTable       func(context.Context) (report.PricingView, error)
	ReadAutostart        func(context.Context) (bool, error)
	SetAutostart         func(context.Context, bool) error
	PreviewCCS           func(context.Context, string) (ccsimport.ImportPreview, error)
	CommitCCS            func(context.Context, string, history.RollupConflictPolicy, bool) (ccsimport.ImportReport, error)
	DiscardCCS           func(string)
	CCSPath, PricingPath string
	OpenPath             func(string) error
}

type SourcePath struct{ App, Path string }

// Result is published atomically. A failed replacement preserves its prior
// data and Revision, so a table never loses its scroll anchor on error.
type Result[T any] struct {
	Value       T
	Known, Busy bool
	Err         error
	Revision    uint64
}

type Auxiliary struct {
	opts      AuxiliaryOptions
	mu        sync.Mutex
	price     Result[report.PricingView]
	cache     Result[report.CacheInfo]
	paths     Result[[]SourcePath]
	autostart Result[bool]
	preview   Result[ccsimport.ImportPreview]
	imported  Result[ccsimport.ImportReport]
	open      Result[struct{}]
}

func NewAuxiliary(opt AuxiliaryOptions) *Auxiliary {
	if opt.Context == nil {
		opt.Context = context.Background()
	}
	return &Auxiliary{opts: opt}
}

func (a *Auxiliary) notify() {
	if a.opts.Invalidate != nil && a.opts.Context.Err() == nil {
		a.opts.Invalidate()
	}
}

func snapshot[T any](a *Auxiliary, p *Result[T]) Result[T] {
	a.mu.Lock()
	defer a.mu.Unlock()
	return *p
}

func runAux[T any](a *Auxiliary, slot *Result[T], op func(context.Context) (T, error)) bool {
	if op == nil || a.opts.Context.Err() != nil {
		return false
	}
	a.mu.Lock()
	if slot.Busy {
		a.mu.Unlock()
		return false
	}
	slot.Busy, slot.Err = true, nil
	a.mu.Unlock()
	a.notify()
	go func() {
		v, err := op(a.opts.Context)
		a.mu.Lock()
		slot.Busy, slot.Err = false, err
		if err == nil {
			slot.Value, slot.Known = v, true
			slot.Revision++
		}
		a.mu.Unlock()
		a.notify()
	}()
	return true
}

func (a *Auxiliary) LoadPrices() bool {
	if a.opts.ReadPriceTable == nil {
		return false
	}
	return runAux(a, &a.price, func(ctx context.Context) (report.PricingView, error) {
		table, err := a.opts.ReadPriceTable(ctx)
		if err != nil {
			return table, err
		}
		table.Entries = slices.Clone(table.Entries)
		slices.SortFunc(table.Entries, func(a, b pricing.PricingEntry) int {
			return cmp.Or(cmp.Compare(a.Source, b.Source), cmp.Compare(a.Prefix, b.Prefix),
				cmp.Compare(valueOrEmpty(a.Channel), valueOrEmpty(b.Channel)), cmp.Compare(valueOrEmpty(a.Name), valueOrEmpty(b.Name)))
		})
		return table, nil
	})
}
func (a *Auxiliary) LoadCache() bool     { return runAux(a, &a.cache, a.opts.ReadCache) }
func (a *Auxiliary) LoadPaths() bool     { return runAux(a, &a.paths, a.opts.ReadPaths) }
func (a *Auxiliary) LoadAutostart() bool { return runAux(a, &a.autostart, a.opts.ReadAutostart) }
func (a *Auxiliary) Rebuild() bool       { return runAux(a, &a.cache, a.opts.Rebuild) }

func (a *Auxiliary) Autostart(on bool) {
	if a.opts.SetAutostart == nil {
		return
	}
	runAux(a, &a.autostart, func(ctx context.Context) (bool, error) { return on, a.opts.SetAutostart(ctx, on) })
}

func (a *Auxiliary) OpenPricing() {
	if a.opts.OpenPath == nil || a.opts.PricingPath == "" {
		return
	}
	runAux(a, &a.open, func(context.Context) (struct{}, error) { return struct{}{}, a.opts.OpenPath(a.opts.PricingPath) })
}

func (a *Auxiliary) StartPreview(zone string) {
	if a.opts.PreviewCCS == nil {
		return
	}
	a.DiscardPreview()
	runAux(a, &a.preview, func(ctx context.Context) (ccsimport.ImportPreview, error) { return a.opts.PreviewCCS(ctx, zone) })
}

func (a *Auxiliary) DiscardPreview() {
	a.mu.Lock()
	if a.preview.Busy || a.imported.Busy {
		a.mu.Unlock()
		return
	}
	id := a.preview.Value.PlanID
	a.preview = Result[ccsimport.ImportPreview]{}
	a.mu.Unlock()
	if id != "" && a.opts.DiscardCCS != nil {
		a.opts.DiscardCCS(id)
	}
	a.notify()
}

func (a *Auxiliary) Import(useSource, overlap bool) {
	if a.opts.CommitCCS == nil {
		return
	}
	p := snapshot(a, &a.preview)
	if !p.Known || p.Busy {
		return
	}
	policy := history.KeepExisting
	if useSource {
		policy = history.TakeSource
	}
	runAux(a, &a.imported, func(ctx context.Context) (ccsimport.ImportReport, error) {
		out, err := a.opts.CommitCCS(ctx, p.Value.PlanID, policy, overlap)
		a.mu.Lock()
		a.preview = Result[ccsimport.ImportPreview]{}
		a.mu.Unlock()
		if err == nil {
			a.LoadCache()
		}
		return out, err
	})
}
