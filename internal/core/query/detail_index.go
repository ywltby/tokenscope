package query

import (
	"context"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// Keep positions in the frozen row order, never copies of request bodies.
// Only the summary's own dimension needs an index for row clicks.
type detailGroup struct {
	key       string
	positions []int
}

type detailIndex struct {
	mu     sync.Mutex
	groups []detailGroup // immutable after publication
}

type detailBuilder struct {
	positions map[string][]int
	charge    retained
}

// Bound optional work even for very high cardinality projects. The shared
// query budget is checked again when publishing the completed index.
const maxDetailIndexBytes = MaxRetainedQueryBytes / 16

func (s *Snapshot) newDetailBuilder() detailBuilder {
	s.details.mu.Lock()
	defer s.details.mu.Unlock()
	if s.details.groups != nil {
		return detailBuilder{}
	}
	return indexFor(s.prepared.By, len(s.rows))
}

func indexFor(by aggregate.GroupBy, n int) detailBuilder {
	if n <= maxDetailIndexBytes/int(unsafe.Sizeof(int(0))) {
		switch by {
		case aggregate.ByDay, aggregate.ByModel, aggregate.ByProject:
			return detailBuilder{positions: make(map[string][]int)}
		}
	}
	return detailBuilder{}
}

func (b *detailBuilder) add(s *Snapshot, e model.UsageEvent, position int) {
	b.addFor(s, s.prepared.By, aggregate.Event{TS: e.TS, Agent: e.Agent, Model: e.Model, Project: e.Project, ModelMissing: e.ModelMissing, SessionUsage: e.SessionUsage}, position)
}

func (b *detailBuilder) addFor(s *Snapshot, by aggregate.GroupBy, e aggregate.Event, position int) {
	var key string
	switch by {
	case aggregate.ByModel:
		if e.SessionUsage != nil && len(e.SessionUsage.Models) > 1 {
			for _, part := range e.SessionUsage.Models {
				b.addKey(s.Pricing().UsageModelKey(e.Agent, part.Model, true), position)
				if b.positions == nil {
					break
				}
			}
			return
		}
		key = s.Pricing().UsageModelKey(e.Agent, e.Model, e.ModelMissing)
	case aggregate.ByProject:
		key = e.Project
	case aggregate.ByDay:
		key = civilDate(e.TS.In(s.Timezone()))
	}
	b.addKey(key, position)
}

func (b *detailBuilder) addKey(key string, position int) {
	prev := b.positions[key]
	if prev == nil {
		b.charge.add(len(key), int(unsafe.Sizeof(detailGroup{})))
	}
	next := append(prev, position)
	b.charge.slice(cap(next)-cap(prev), unsafe.Sizeof(position))
	if b.charge.overflow || b.charge.n > maxDetailIndexBytes {
		b.positions = nil
		return
	}
	b.positions[key] = next
}

func (b *detailBuilder) groups() []detailGroup {
	groups := make([]detailGroup, 0, len(b.positions))
	for key, pos := range b.positions {
		groups = append(groups, detailGroup{strings.Clone(key), pos})
	}
	return groups
}

func (s *Snapshot) publishDetailIndex(b detailBuilder) {
	if len(b.positions) == 0 {
		return
	}
	groups := b.groups()
	slices.SortFunc(groups, func(a, b detailGroup) int { return strings.Compare(a.key, b.key) })
	s.details.mu.Lock()
	defer s.details.mu.Unlock()
	if s.details.groups == nil && s.manager.reserve(s, b.charge.n) == nil {
		s.details.groups = groups
	}
}

func (s *Snapshot) detailPositions(modelKey, project, day *string) ([]int, bool) {
	var key string
	switch {
	case modelKey != nil && project == nil && day == nil && s.prepared.By == aggregate.ByModel:
		key = *modelKey
	case project != nil && modelKey == nil && day == nil && s.prepared.By == aggregate.ByProject:
		key = *project
	case day != nil && modelKey == nil && project == nil && s.prepared.By == aggregate.ByDay:
		key = *day
	default:
		return nil, false
	}
	s.details.mu.Lock()
	groups := s.details.groups
	s.details.mu.Unlock()
	if groups == nil {
		return nil, false
	}
	i, found := slices.BinarySearchFunc(groups, key, func(g detailGroup, key string) int { return strings.Compare(g.key, key) })
	if !found {
		return nil, true
	}
	return groups[i].positions, true
}

func (s *Snapshot) indexedEvents(ctx context.Context, positions []int, after, limit int, visit func(int, history.QueryEvent) error) error {
	start, _ := slices.BinarySearch(positions, after)
	positions = positions[start:min(start+limit, len(positions))]
	for len(positions) > 0 {
		batch := positions[:min(len(positions), pageBatch)]
		ids := make([]int64, len(batch))
		for i, pos := range batch {
			ids[i] = s.rows[pos].ID
		}
		rows, err := s.prepared.Read.FetchQueryEvents(ctx, ids)
		if err != nil {
			return err
		}
		for i, row := range rows {
			if err := visit(batch[i], row); err != nil {
				return err
			}
		}
		positions = positions[len(batch):]
	}
	return ctx.Err()
}
