package query

import (
	"context"
	"slices"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
)

var dimensions = [...]aggregate.GroupBy{aggregate.ByDay, aggregate.ByModel, aggregate.ByProject, aggregate.ByAgent}

// Each slot uses the same row order, coverage and pricing as the foreground.
// The foreground's own slot remains empty. See inheritParts for validation.
type groupParts [len(dimensions)][]summaryPart

type groupJob struct {
	id     string
	cancel context.CancelFunc
	done   chan struct{}
}

// WarmGroups starts only for an already published dashboard. It never opens
// an additional read transaction or renews an idle session. A new foreground
// query cancels the job and may take any complete blocks published so far.
func (m *Manager) WarmGroups(parent context.Context, id string) <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || id != m.latest || m.sessions[id] == nil || parent.Err() != nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	if m.warming != nil && m.warming.id == id {
		return m.warming.done
	}
	ctx, cancel := context.WithCancel(parent)
	job := &groupJob{id, cancel, make(chan struct{})}
	prior := m.warming
	if prior != nil {
		prior.cancel()
	}
	m.warming = job
	m.work.Go(func() {
		defer close(job.done)
		defer cancel()
		if prior != nil {
			<-prior.done
		}
		if ctx.Err() == nil {
			// Optional work. Errors leave gaps for the normal summary reader.
			_ = m.withSnapshot(id, false, func(s *Snapshot) error { return s.warm(ctx) })
		}
		m.mu.Lock()
		if m.warming == job {
			m.warming = nil
		}
		m.mu.Unlock()
	})
	return job.done
}

type groupBlock struct {
	state *aggregate.State
	index detailBuilder
}

type groupBlocks [len(dimensions)]groupBlock

func (s *Snapshot) newGroupBlocks(first, count int, skip [len(dimensions)]bool) *groupBlocks {
	var blocks *groupBlocks
	for i, by := range dimensions {
		if by == s.prepared.By || skip[i] {
			continue
		}
		if blocks == nil {
			blocks = new(groupBlocks)
		}
		blocks[i] = groupBlock{aggregate.NewState(by, s.Timezone(), s.Pricing()), indexFor(by, first+count)}
	}
	return blocks
}

func (b *groupBlocks) push(s *Snapshot, e aggregate.PricedEvent, position int) error {
	for i := range b {
		g := &b[i]
		if g.state == nil {
			continue
		}
		if err := g.state.PushPriced(e); err != nil {
			return err
		}
		if g.index.positions != nil {
			g.index.addFor(s, dimensions[i], e.Event, position)
		}
	}
	return nil
}

func (s *Snapshot) warm(ctx context.Context) error {
	if err := s.ensureIndex(ctx); err != nil {
		return err
	}
	parts := s.summaryParts()
	if len(parts) == 0 || s.PricingRevision() == "" {
		return nil
	}
	var disabled [len(dimensions)]bool
	pricer := aggregate.NewState(s.prepared.By, s.Timezone(), s.Pricing())
	pricer.SetCoveredDetail(s.RollupSelection().CoveredDetail)
	for _, span := range parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		skip := disabled
		for i := range dimensions {
			skip[i] = skip[i] || overlaps(s.other[i], span)
		}
		blocks := s.newGroupBlocks(span.first, span.count, skip)
		if blocks == nil {
			continue
		}
		position := 0
		err := s.forSummaryRange(ctx, span.first, span.first+span.count, func(e model.UsageEvent) error {
			err := blocks.push(s, pricer.PriceEvent(e), position)
			position++
			return err
		}, &detailBuilder{})
		if err != nil {
			return err
		}
		for slot, block := range blocks {
			if block.state == nil {
				continue
			}
			part := freezePart(block.state, block.index, span.first, span.count)
			if !s.publishOther(ctx, slot, part) {
				disabled[slot] = true
			}
		}
	}
	return s.saveDashboard(ctx, parts)
}

func overlaps(parts []summaryPart, span summaryPart) bool {
	i := partOffset(parts, span.first)
	return i > 0 && parts[i-1].first+parts[i-1].count > span.first || i < len(parts) && parts[i].first < span.first+span.count
}

func partOffset(parts []summaryPart, first int) int {
	i, _ := slices.BinarySearchFunc(parts, first, func(p summaryPart, first int) int { return p.first - first })
	return i
}

// Copy only block descriptors. Other queries may already own the previous
// immutable slice and can keep it after this session is released.
func (s *Snapshot) publishOther(ctx context.Context, slot int, p summaryPart) bool {
	s.partsMu.Lock()
	defer s.partsMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	old := s.other[slot]
	i := partOffset(old, p.first)
	next := make([]summaryPart, len(old)+1)
	copy(next, old[:i])
	next[i] = p
	copy(next[i+1:], old[i:])
	size := partsBytes(next)
	if size > maxPartsBytes || s.manager.reserve(s, max(0, size-partsBytes(old))) != nil {
		return false
	}
	s.other[slot] = next
	return true
}
