package query

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

// Only borrow immutable data. A refresh always owns a new read transaction,
// namespace, source diagnostics, prices, and rollup selection.
func (s *Snapshot) prepareRows(ctx context.Context, previous string) error {
	if previous == "" {
		return s.initialRows(ctx)
	}
	reused := false
	err := s.manager.withSnapshot(previous, false, func(old *Snapshot) error {
		p, prior := s.prepared, old.prepared
		if !sameValue(p.Agent, prior.Agent) || p.DisabledApps != prior.DisabledApps {
			return nil
		}
		added, ok, err := p.Read.AddedRows(ctx, prior.Read, old.generation, s.generation, p.apps())
		if err != nil || !ok {
			return err
		}
		// A moving range needs a fresh request selection. Unbounded queries
		// can reuse the frozen response slots alongside ordinary appends.
		if old.requests != nil && (p.Range.Kind() != timeutil.RangeUnbounded || prior.Range.Kind() != timeutil.RangeUnbounded) {
			return nil
		}
		if err := s.resolveRollups(old); err != nil {
			return err
		}
		if !old.indexReady() {
			// A regroup during startup can reuse coverage, but must not
			// access an index that is still being built.
			reused = true
			return s.startRows(ctx)
		}
		if p.Range.Kind() == timeutil.RangeUnbounded && prior.Range.Kind() == timeutil.RangeUnbounded {
			s.requests = old.requests
			s.rows = mergeRows(old.rows, added)
			if len(added) > 0 {
				s.numberTies()
			}
		} else {
			// Relative ranges can move even without a write (including
			// future-dated events). Resolve membership on this snapshot.
			if err := s.buildRows(ctx); err != nil {
				return err
			}
			if slices.EqualFunc(s.rows, old.rows, func(a, b rowIndex) bool { return a.ID == b.ID }) {
				s.rows = old.rows
			}
		}
		s.inheritParts(old)
		reused = true
		return ctx.Err()
	})
	if err != nil && !errors.Is(err, ErrQueryExpired) {
		return err
	}
	if !reused {
		return s.initialRows(ctx)
	}
	return nil
}

func (s *Snapshot) samePricingZone(old *Snapshot) bool {
	return s.PricingRevision() != "" && s.PricingRevision() == old.PricingRevision() &&
		s.TZLabel() == old.TZLabel() && reflect.DeepEqual(s.Timezone(), old.Timezone())
}

// old is supplied only for the same database and app. A single insert can
// change the winner of a coverage bucket, so require an identical generation.
func (s *Snapshot) resolveRollups(old *Snapshot) error {
	p := &s.prepared
	resolve := p.SelectRollups
	p.SelectRollups = nil // never retain the source rows or preparation context
	if resolve == nil {
		p.ReuseRollups = false
		return nil
	}
	if old != nil && p.ReuseRollups && old.prepared.ReuseRollups && s.generation == old.generation &&
		s.Range().Kind() == timeutil.RangeUnbounded && old.Range().Kind() == timeutil.RangeUnbounded && s.samePricingZone(old) {
		p.RollupSelection = cloneSelection(old.RollupSelection())
		return nil
	}
	selection, err := resolve()
	if err != nil {
		return err
	}
	p.RollupSelection = cloneSelection(selection)
	return nil
}

func sameValue[T comparable](a, b *T) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func mergeRows(old []rowIndex, added []history.QueryRow) []rowIndex {
	if len(added) == 0 {
		return old
	}
	next := make([]rowIndex, len(added))
	for i, row := range added {
		next[i].QueryRow = row
	}
	slices.SortFunc(next, compareIndex)
	out := make([]rowIndex, 0, len(old)+len(next))
	for _, row := range next {
		i, _ := slices.BinarySearchFunc(old, row, compareIndex)
		out = append(out, old[:i]...)
		out = append(out, row)
		old = old[i:]
	}
	return append(out, old...)
}

const (
	summaryBlock  = 4096
	maxPartsBytes = MaxRetainedQueryBytes / 16
)

type summaryPart struct {
	first, count int
	totals       aggregate.DetailPart
	index        []detailGroup // positions relative to first
	bytes        int
}

func partsBytes(parts []summaryPart) int {
	n := cap(parts) * int(unsafe.Sizeof(summaryPart{}))
	for _, p := range parts {
		n += p.bytes
	}
	return n
}

func (s *Snapshot) summaryParts() []summaryPart {
	s.partsMu.Lock()
	defer s.partsMu.Unlock()
	return s.parts // immutable after publication
}

// Called only after establishing that existing rows haven't been modified.
// A late insertion can split a block, but blocks on both sides remain usable.
func (s *Snapshot) inheritParts(old *Snapshot) {
	p, prior := s.prepared, old.prepared
	if !s.samePricingZone(old) ||
		!reflect.DeepEqual(p.RollupSelection.CoveredDetail, prior.RollupSelection.CoveredDetail) {
		return
	}
	old.partsMu.Lock()
	other, current := old.other, old.parts
	old.partsMu.Unlock()
	// The core API accepts an empty dimension (the implicit day grouping).
	if p.By == "" && prior.By == "" {
		s.parts = s.matchParts(old, current)
	}
	for i, by := range dimensions {
		parts := other[i]
		if by == prior.By {
			parts = current
		}
		if by == p.By {
			s.parts = s.matchParts(old, parts)
		} else {
			s.other[i] = s.matchParts(old, parts)
		}
	}
}

func (s *Snapshot) matchParts(old *Snapshot, parts []summaryPart) []summaryPart {
	if len(parts) == 0 {
		return nil
	}
	if len(s.rows) > 0 && &s.rows[0] == &old.rows[0] {
		return parts
	}
	kept := make([]summaryPart, 0, len(parts))
	for _, part := range parts {
		// Coalesce short tails as the history grows instead of keeping one
		// tiny block per refresh indefinitely.
		if part.count < summaryBlock/2 {
			continue
		}
		before := old.rows[part.first : part.first+part.count]
		at, found := slices.BinarySearchFunc(s.rows, before[0], compareIndex)
		if !found || len(s.rows)-at < part.count {
			continue
		}
		if slices.EqualFunc(before, s.rows[at:at+part.count], func(a, b rowIndex) bool { return a.ID == b.ID }) {
			part.first = at
			kept = append(kept, part)
		}
	}
	return kept
}

func (s *Snapshot) readPart(ctx context.Context, state *aggregate.State, first, end int) (summaryPart, error) {
	block := state.NewDetailState()
	index := s.newDetailBuilder()
	if err := s.forSummaryRange(ctx, first, end, block.PushEvent, &index); err != nil {
		return summaryPart{}, err
	}
	return freezePart(block, index, first, end-first), nil
}

func freezePart(block *aggregate.State, index detailBuilder, first, count int) summaryPart {
	totals, n := block.FreezeDetails()
	var groups []detailGroup
	if index.positions != nil {
		groups = index.groups()
		n += index.charge.n
	}
	return summaryPart{first, count, totals, groups, n}
}

func (b *detailBuilder) merge(part summaryPart) {
	if len(part.index) == 0 {
		// Never publish a partial index. The normal filtered scan remains
		// available even if one block exceeded its optional budget.
		b.positions = nil
		return
	}
	for _, g := range part.index {
		for _, pos := range g.positions {
			if b.positions == nil {
				return
			}
			b.addKey(g.key, part.first+pos)
		}
	}
}

// Aggregate reuses only runs of unchanged request facts. Reapply the current
// rollups and produce a new result, including labels and totals, every time.
func (s *Snapshot) Aggregate(ctx context.Context) (aggregate.Aggregated, error) {
	if s.resume != nil && !s.indexReady() {
		return s.resume.summary(ctx)
	}
	state := aggregate.NewState(s.prepared.By, s.Timezone(), s.Pricing())
	selection := s.RollupSelection()
	state.SetCoveredDetail(selection.CoveredDetail)
	index := s.newDetailBuilder()
	previous := s.summaryParts()
	var saved []summaryPart
	n := 0
	for i, next := 0, 0; i < len(s.rows); {
		if err := ctx.Err(); err != nil {
			return aggregate.Aggregated{}, err
		}
		var part summaryPart
		if next < len(previous) && previous[next].first == i {
			part = previous[next]
			next++
		} else {
			end := min(i+summaryBlock, len(s.rows))
			if next < len(previous) {
				end = min(end, previous[next].first)
			}
			var err error
			part, err = s.readPart(ctx, state, i, end)
			if err != nil {
				return aggregate.Aggregated{}, err
			}
		}
		if err := state.MergeDetails(part.totals); err != nil {
			return aggregate.Aggregated{}, err
		}
		index.merge(part)
		if n+part.bytes <= maxPartsBytes {
			saved = append(saved, part)
			n += part.bytes
		}
		i += part.count
	}
	if err := s.visitCountOnly(ctx, state.PushEvent); err != nil {
		return aggregate.Aggregated{}, err
	}
	result, err := s.finishAggregate(state)
	if err != nil {
		return aggregate.Aggregated{}, err
	}
	if err := ctx.Err(); err != nil {
		return aggregate.Aggregated{}, err
	}
	s.publishDetailIndex(index)
	if size := partsBytes(saved); len(saved) > len(previous) && size <= maxPartsBytes {
		s.partsMu.Lock()
		if len(s.parts) == len(previous) && s.manager.reserve(s, max(0, size-partsBytes(previous))) == nil {
			s.parts = saved
		}
		s.partsMu.Unlock()
	}
	return result, nil
}

func (s *Snapshot) finishAggregate(state *aggregate.State) (aggregate.Aggregated, error) {
	if s.requests != nil {
		for _, e := range s.requests.withoutTranscript {
			if err := state.Push(e); err != nil {
				return aggregate.Aggregated{}, err
			}
		}
		for _, b := range s.requests.balances {
			if err := state.AddSessionBalance(b.event, b.unassigned); err != nil {
				return aggregate.Aggregated{}, err
			}
		}
	}
	for _, row := range s.RollupSelection().Contributions {
		if err := state.PushRollup(row); err != nil {
			return aggregate.Aggregated{}, err
		}
	}
	state.SetOpenCodeBalance(s.prepared.OpenCodeBalance)
	return state.Finish()
}
