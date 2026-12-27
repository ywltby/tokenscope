package query

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync/atomic"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const maxDashboardBytes = 1 << 20
const maxTailRecordBytes = 4096

// Store only the last complete selection. Session identity, cursors, diagnostics
// and the event index always belong to the newly pinned transaction.
type savedDashboard struct {
	Rows        int
	RecordBytes int
	Groups      map[aggregate.GroupBy]json.RawMessage
	Checksum    string
}

func (s *Snapshot) canResume() bool {
	// Unnamed POSIX rules all resolve to "local", even if their offsets
	// and transitions differ between two application runs.
	return s.requests == nil && s.prepared.CacheDashboard && s.PricingRevision() != "" && s.Range().Kind() == timeutil.RangeUnbounded &&
		s.TZLabel() != "" && s.TZLabel() != "local"
}

func (s *Snapshot) dashboardChecksum(ctx context.Context, d savedDashboard) (string, error) {
	// Increase the version whenever aggregation semantics or the format change.
	p := &s.prepared
	count, highest, err := p.Read.DashboardExtent(ctx)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal([]any{"dashboard-summary-v7", p.OpenCodeBalance, s.generation, count, highest, p.apps(), p.PricingRevision,
		p.TZLabel, p.Timezone.String(), p.RollupSelection, d.Rows, d.RecordBytes, d.Groups})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// Fold only complete sets of precomputed blocks. Never scan extra events for
// the disk cache. Give the visible grouping first choice of the byte budget.
func (s *Snapshot) saveDashboard(ctx context.Context, current []summaryPart) error {
	if !s.canResume() || s.resume != nil || len(s.rows) < summaryBlock {
		return nil
	}
	d := savedDashboard{Rows: len(s.rows), Groups: make(map[aggregate.GroupBy]json.RawMessage)}
	remaining := maxDashboardBytes - 512 // envelope, dimension keys and checksum
	add := func(by aggregate.GroupBy, parts []summaryPart) error {
		state := aggregate.NewState(by, s.Timezone(), s.Pricing())
		first := 0
		for _, part := range parts {
			if err := ctx.Err(); err != nil {
				return err
			}
			if part.first != first {
				return nil
			}
			if err := state.MergeDetails(part.totals); err != nil {
				return err
			}
			first += part.count
		}
		if first != d.Rows {
			return nil
		}
		result, err := s.finishAggregate(state)
		if err != nil || len(result.Groups) > summaryBlock || len(result.DataGroups()) == 0 {
			return err
		}
		payload, err := json.Marshal(result)
		if err != nil || len(payload) > remaining {
			return err
		}
		d.Groups[by] = payload
		remaining -= len(payload)
		return nil
	}
	if err := add(s.prepared.By, current); err != nil {
		return err
	}
	for i, by := range dimensions {
		if by != s.prepared.By {
			if err := add(by, s.other[i]); err != nil {
				return err
			}
		}
	}
	if len(d.Groups) == 0 {
		return nil
	}
	for _, r := range s.rows {
		d.RecordBytes += len(r.RecordID)
	}
	sum, err := s.dashboardChecksum(ctx, d)
	if err != nil {
		return err
	}
	d.Checksum = sum
	raw, err := json.Marshal(d)
	if err != nil || len(raw) > maxDashboardBytes {
		return err
	}
	return s.prepared.Read.StoreDashboard(ctx, s.generation, string(raw))
}

// The read-only payload can serve the summary even while the index worker
// is running. The token serializes promotion with an early drill or next page.
type dashboardResume struct {
	payload            json.RawMessage
	count, recordBytes int
	building           chan struct{}
	ready              atomic.Bool
	tail               atomic.Pointer[rowIndex]
}

func (s *Snapshot) loadDashboard(ctx context.Context) bool {
	if !s.canResume() {
		return false
	}
	raw, err := s.prepared.Read.LoadDashboard(ctx, maxDashboardBytes)
	if err != nil {
		return false
	}
	var d savedDashboard
	if json.Unmarshal([]byte(raw), &d) != nil || d.Rows < summaryBlock || d.RecordBytes < 0 ||
		d.Rows > MaxRetainedQueryBytes/int(unsafe.Sizeof(rowIndex{})) || d.RecordBytes > MaxRetainedQueryBytes {
		return false
	}
	sum, err := s.dashboardChecksum(ctx, d)
	if err != nil || sum != d.Checksum {
		return false
	}
	r := &dashboardResume{payload: d.Groups[s.prepared.By], count: d.Rows, recordBytes: d.RecordBytes, building: make(chan struct{}, 1)}
	result, err := r.summary(ctx)
	if err != nil || result.By != s.prepared.By || len(result.DataGroups()) == 0 || len(result.DataGroups()) == len(result.Groups) {
		return false
	}
	s.resume = r
	return true
}

func (r *dashboardResume) summary(ctx context.Context) (aggregate.Aggregated, error) {
	var result aggregate.Aggregated
	if err := ctx.Err(); err != nil {
		return result, err
	}
	err := json.Unmarshal(r.payload, &result)
	return result, err
}

func (s *Snapshot) indexReady() bool {
	return s.resume == nil || s.resume.ready.Load()
}

// The latest sequential cursor can continue immediately while warming.
// Random seeks, filtered pages and the transition to rollups use the full
// index. Racing readers can only cause a miss, never advance another cursor.
func (s *Snapshot) earlyPage(ctx context.Context, filter EventFilter) (EventList, bool, error) {
	n := 200
	if filter.Limit != nil {
		n = *filter.Limit
	}
	page := &Snapshot{id: s.id, prepared: s.prepared, rows: make([]rowIndex, 0, n+1)}
	var after *history.QueryRow
	if filter.Before != nil {
		last := s.resume.tail.Load()
		if last == nil {
			return EventList{}, false, nil
		}
		page.rows = append(page.rows, *last)
		if _, err := page.locate(*filter.Before, drillFingerprint(filter, nil)); err != nil {
			return EventList{}, false, nil
		}
		after = &last.QueryRow
	}
	rows, err := s.prepared.Read.DashboardPage(ctx, s.prepared.apps(), after, n)
	if err != nil {
		return EventList{}, true, err
	}
	if len(rows) != n {
		return EventList{}, false, nil
	}
	// Preserve the last sequence when a tied timestamp spans pages.
	for _, r := range rows {
		page.rows = append(page.rows, rowIndex{QueryRow: r})
	}
	page.numberTies()
	result, err := page.events(ctx, filter)
	if err == nil && len(rows) > 0 {
		tail := page.rows[len(page.rows)-1]
		if len(tail.RecordID) <= maxTailRecordBytes {
			s.resume.tail.Store(&tail)
		}
	}
	result.Total = uint64(s.resume.count) + uint64(len(s.drill))
	return result, true, err
}

func (s *Snapshot) ensureIndex(ctx context.Context) error {
	if s.indexReady() {
		return nil
	}
	r := s.resume
	select {
	case r.building <- struct{}{}:
		defer func() { <-r.building }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.indexReady() {
		return nil
	}
	// Only publish a complete build. A canceled warmer leaves no partial
	// index behind and the foreground caller can retry on the same snapshot.
	work := &Snapshot{prepared: s.prepared, manager: s.manager, rows: make([]rowIndex, 0, r.count)}
	if !work.prefetch(ctx) {
		if err := ctx.Err(); err != nil {
			return err
		}
		work.rows, work.parts, work.other = make([]rowIndex, 0, r.count), nil, groupParts{}
		if err := work.buildRows(ctx); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	recordBytes := 0
	for _, row := range work.rows {
		recordBytes += len(row.RecordID)
	}
	if len(work.rows) != r.count || recordBytes != r.recordBytes {
		return errors.New("历史索引与汇总不一致")
	}
	s.rows = work.rows
	if s.manager.reserve(s, partsBytes(work.parts)) == nil {
		s.parts = work.parts
	}
	if len(s.parts) > 0 && s.parts[len(s.parts)-1].first+s.parts[len(s.parts)-1].count == r.count {
		index := s.newDetailBuilder()
		for _, part := range s.parts {
			index.merge(part)
		}
		s.publishDetailIndex(index)
	}
	for i, parts := range work.other {
		if s.manager.reserve(s, partsBytes(parts)) == nil {
			s.other[i] = parts
		}
	}
	r.ready.Store(true)
	return nil
}
