package query

import (
	"context"
	"runtime"
	"slices"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

// For an initial full dashboard the same projection supplies both the index
// and the first summary. Keep the index-only path for bounded queries and for
// callers that don't need a summary. Prefetch failures must not prevent paging.
func (s *Snapshot) initialRows(ctx context.Context) error {
	if err := s.resolveRollups(nil); err != nil {
		return err
	}
	if err := s.indexRequests(ctx); err != nil {
		return err
	}
	if s.requests != nil {
		return s.buildRows(ctx)
	}
	return s.startRows(ctx)
}

func (s *Snapshot) startRows(ctx context.Context) error {
	if s.loadDashboard(ctx) {
		return ctx.Err()
	}
	if s.prepared.PrefetchSummary && s.Range().Kind() == timeutil.RangeUnbounded {
		if s.prefetch(ctx) {
			return ctx.Err()
		}
		s.rows, s.parts, s.other = nil, nil, groupParts{}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return s.buildRows(ctx)
}

func dashboardRow(e history.QueryEvent) rowIndex {
	return rowIndex{QueryRow: history.QueryRow{TS: e.Event.TS, RecordID: e.Event.RecordID, ID: e.ID}}
}

func (s *Snapshot) prefetch(parent context.Context) bool {
	ctx, cancel := context.WithCancel(parent)
	batches := make(chan []history.QueryEvent, 2)
	var readErr error
	go func() {
		readErr = s.prepared.Read.StreamDashboard(ctx, s.prepared.apps(), func(batch []history.QueryEvent) error {
			select {
			case batches <- batch:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		close(batches)
	}()
	// Join the reader before retrying on or closing this transaction.
	defer func() {
		cancel()
		for range batches {
		}
	}()
	state := aggregate.NewState(s.prepared.By, s.Timezone(), s.Pricing())
	state.SetCoveredDetail(s.RollupSelection().CoveredDetail)
	block, index := state.NewDetailState(), s.newDetailBuilder()
	var seed *groupSeed
	if s.manager.config.PrecomputeGroups && runtime.GOMAXPROCS(0) >= 3 && s.PricingRevision() != "" {
		seed = &groupSeed{}
	}
	first, used := 0, 0
	finish := func() {
		part := freezePart(block, index, first, len(s.rows)-first)
		used += part.bytes
		if used <= maxPartsBytes {
			s.parts = append(s.parts, part)
			if seed != nil && part.count == summaryBlock {
				seed.offer(ctx, s, first)
			}
		}
		first = len(s.rows)
		block, index = state.NewDetailState(), s.newDetailBuilder()
	}
	// The time index already supplies descending timestamps. Only equal
	// instants need a local sort, including ties spanning SQL pages.
	var tied []history.QueryEvent
	flush := func() bool {
		if len(tied) > 1 {
			slices.SortFunc(tied, func(a, b history.QueryEvent) int { return compareIndex(dashboardRow(a), dashboardRow(b)) })
		}
		for _, item := range tied {
			s.rows = append(s.rows, dashboardRow(item))
			if used > maxPartsBytes {
				continue
			}
			e := block.PriceEvent(item.Event)
			if err := block.PushPriced(e); err != nil {
				return false
			}
			if seed != nil {
				if len(seed.events) == pageBatch {
					seed.events = slices.Grow(seed.events, summaryBlock-pageBatch)
				}
				seed.events = append(seed.events, e)
			}
			if index.positions != nil {
				index.addFor(s, s.prepared.By, e.Event, len(s.rows)-1-first)
			}
			if len(s.rows)-first == summaryBlock {
				finish()
			}
		}
		tied = tied[:0]
		return true
	}
	for batch := range batches {
		if ctx.Err() != nil {
			return false
		}
		for i := range batch {
			if len(tied) > 0 && !tied[0].Event.TS.Equal(batch[i].Event.TS) && !flush() {
				return false
			}
			if len(tied) == summaryBlock {
				return false
			}
			tied = append(tied, batch[i])
		}
	}
	if readErr != nil || !flush() {
		return false
	}
	if used <= maxPartsBytes && len(s.rows) > first {
		finish()
	}
	if partsBytes(s.parts) > maxPartsBytes {
		s.parts = nil
	}
	s.numberTies()
	if seed != nil {
		seed.collect(s)
	}
	return true
}

// One optional worker can fold an already priced block while the foreground
// handles the next one. Never wait for it. WarmGroups fills any gaps after
// publication, including on machines without spare execution threads.
type groupSeed struct {
	events  []aggregate.PricedEvent
	pending chan [len(dimensions)]summaryPart
	full    [len(dimensions)]bool
}

func (g *groupSeed) collect(s *Snapshot) {
	select {
	case parts := <-g.pending:
		g.pending = nil
		for i, p := range parts {
			if p.count == 0 {
				continue
			}
			next := append(s.other[i], p)
			if partsBytes(next) > maxPartsBytes {
				g.full[i] = true
				next[len(next)-1] = summaryPart{}
				continue
			}
			s.other[i] = next
		}
	default:
	}
}

func (g *groupSeed) offer(ctx context.Context, s *Snapshot, first int) {
	g.collect(s)
	if g.pending != nil {
		g.events = g.events[:0]
		return
	}
	blocks := s.newGroupBlocks(first, summaryBlock, g.full)
	if blocks == nil {
		g.events = g.events[:0]
		return
	}
	done := make(chan [len(dimensions)]summaryPart, 1)
	events := g.events
	g.pending, g.events = done, nil
	s.manager.work.Go(func() {
		var parts [len(dimensions)]summaryPart
		defer close(done)
		for i, e := range events {
			if i%pageBatch == 0 && ctx.Err() != nil {
				return
			}
			if err := blocks.push(s, e, i); err != nil {
				return
			}
		}
		for i, b := range blocks {
			if b.state != nil {
				parts[i] = freezePart(b.state, b.index, first, len(events))
			}
		}
		done <- parts
	})
}
