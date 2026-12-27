// Package query owns frozen, budgeted history sessions used by summary and detail views.
package query

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const (
	MaxActiveQueries      = 8
	MaxRetainedQueryBytes = 256 * 1024 * 1024
	IdleTTL               = 10 * time.Minute
	pageBatch             = 256
)

var (
	ErrQueryExpired = errors.New("query_expired")
	ErrQueryBudget  = errors.New("查询保留数据超出预算")
)

type Config struct {
	MaxActive        int
	BudgetBytes      int
	Clock            func() time.Time
	Random           io.Reader
	PrecomputeGroups bool
}

// Prepared transfers ownership of Read and immutable pricing/collection
// metadata to the manager. Read must outlive the preparation context.
type Prepared struct {
	Read                             *history.ReadSnapshot
	Pricing                          *pricing.Pricing
	PricingRevision, MainFingerprint string
	AsOf                             time.Time
	Timezone                         *time.Location
	TZLabel                          string
	Range                            timeutil.QueryRange
	Agent                            *model.AgentKind
	DisabledApps                     model.DisabledApps
	By                               aggregate.GroupBy
	Auto                             bool
	PrefetchSummary                  bool
	CacheDashboard                   bool
	Warnings                         []string
	RollupSelection                  aggregate.RollupSelection
	OpenCodeBalance                  model.BigTokenCounts
	// SelectRollups defers coverage work until Begin has verified the
	// preceding transaction. ReuseRollups requires group-independent coverage.
	SelectRollups           func() (aggregate.RollupSelection, error)
	ReuseRollups            bool
	Collection              any
	CollectionRetainedBytes int
}

func (p *Prepared) apps() history.QueryApps {
	return history.QueryApps{Agent: p.Agent, Disabled: p.DisabledApps}
}

type QueryHandle struct {
	QueryID         string     `json:"queryId"`
	Generation      uint64     `json:"generation"`
	PricingRevision string     `json:"pricingRevision"`
	Timezone        string     `json:"timezone"`
	AsOf            string     `json:"asOf"`
	Range           *RangeView `json:"range"`
}

type RangeView struct {
	Granularity                      string
	From, To                         *string
	StartLocal, EndLocal, Start, End string
}

type rowIndex struct {
	history.QueryRow
	sequence uint64
}

// Snapshot can be used only for the duration of a WithSnapshot callback.
// Returned data is readonly and remains owned by the snapshot.
type Snapshot struct {
	prepared     Prepared
	id           string
	generation   uint64
	resume       *dashboardResume
	rows         []rowIndex
	requests     *requestIndex
	drill        []drillRow
	details      detailIndex
	partsMu      sync.Mutex
	parts        []summaryPart
	other        groupParts
	manager      *Manager
	refs, charge int // guarded by manager.mu
	lastUsed     time.Time
}

func (s *Snapshot) Pricing() *pricing.Pricing                  { return s.prepared.Pricing }
func (s *Snapshot) PricingRevision() string                    { return s.prepared.PricingRevision }
func (s *Snapshot) QueryID() string                            { return s.id }
func (s *Snapshot) Generation() uint64                         { return s.generation }
func (s *Snapshot) Range() timeutil.QueryRange                 { return s.prepared.Range }
func (s *Snapshot) AsOf() time.Time                            { return s.prepared.AsOf }
func (s *Snapshot) Timezone() *time.Location                   { return s.prepared.Timezone }
func (s *Snapshot) TZLabel() string                            { return s.prepared.TZLabel }
func (s *Snapshot) Collection() any                            { return s.prepared.Collection }
func (s *Snapshot) RollupSelection() aggregate.RollupSelection { return s.prepared.RollupSelection }

func (s *Snapshot) ForEachSummary(ctx context.Context, visit func(model.UsageEvent) error) error {
	if err := s.ensureIndex(ctx); err != nil {
		return err
	}
	index := s.newDetailBuilder()
	if err := s.forSummaryRange(ctx, 0, len(s.rows), visit, &index); err != nil {
		return err
	}
	if err := s.visitCountOnly(ctx, visit); err != nil {
		return err
	}
	s.publishDetailIndex(index)
	return nil
}

func (s *Snapshot) forSummaryRange(ctx context.Context, first, end int, visit func(model.UsageEvent) error, index *detailBuilder) error {
	for start := first; start < end; start += pageBatch {
		rows, err := s.readEvents(ctx, s.eventIDs(start, min(start+pageBatch, end)), s.prepared.Read.FetchQuerySummary)
		if err != nil {
			return err
		}
		for i, row := range rows {
			if err = visit(row.Event); err != nil {
				return err
			}
			if index.positions != nil {
				index.add(s, row.Event, start+i-first)
			}
		}
	}
	return ctx.Err()
}

func (s *Snapshot) eventIDs(start, end int) []int64 {
	ids := make([]int64, end-start)
	for i := range ids {
		ids[i] = s.rows[start+i].ID
	}
	return ids
}

type identityFactory struct {
	once      sync.Once
	mu        sync.Mutex
	namespace string
	err       error
	sequence  uint64
	random    io.Reader
}

var processFactory = identityFactory{random: rand.Reader}

func (f *identityFactory) next() (string, uint64, error) {
	f.once.Do(func() {
		var bytes [16]byte
		if _, err := io.ReadFull(f.random, bytes[:]); err != nil {
			f.err = fmt.Errorf("查询身份随机源不可用，无法建立唯一查询会话: %w", err)
		} else {
			f.namespace = hex.EncodeToString(bytes[:])
		}
	})
	if f.err != nil {
		return "", 0, f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sequence == math.MaxUint64 {
		return "", 0, errors.New("查询序号已耗尽（进程内计数溢出），请重启应用")
	}
	n := f.sequence
	f.sequence++
	return f.namespace, n, nil
}

// Manager is one report service's query registry. Evicted snapshots retain
// their quota and database transaction until the final in-flight lease exits.
type Manager struct {
	mu       sync.Mutex
	sessions map[string]*Snapshot
	latest   string
	warming  *groupJob
	used     int
	config   Config
	factory  *identityFactory
	closed   bool
	work     sync.WaitGroup
	closeErr error
}

func NewManager(config Config) *Manager {
	if config.MaxActive <= 0 {
		config.MaxActive = MaxActiveQueries
	}
	if config.BudgetBytes <= 0 {
		config.BudgetBytes = MaxRetainedQueryBytes
	}
	if config.Clock == nil {
		config.Clock = time.Now
	}
	factory := &processFactory
	if config.Random != nil {
		factory = &identityFactory{random: config.Random}
	}
	return &Manager{sessions: make(map[string]*Snapshot), config: config, factory: factory}
}

func (m *Manager) Begin(ctx context.Context, prepare func(context.Context) (Prepared, error)) (QueryHandle, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return QueryHandle{}, expired("查询注册表已经关闭")
	}
	m.work.Add(1)
	previous := m.latest
	if m.warming != nil {
		m.warming.cancel()
	}
	m.mu.Unlock()
	defer m.work.Done()
	namespace, sequence, err := m.factory.next()
	if err != nil {
		return QueryHandle{}, err
	}
	if err = ctx.Err(); err != nil {
		return QueryHandle{}, err
	}
	p, err := prepare(ctx)
	accepted := false
	defer func() {
		if !accepted && p.Read != nil {
			m.recordClose(p.Read.Close())
		}
	}()
	if err != nil {
		return QueryHandle{}, err
	}
	if p.Read == nil || p.Pricing == nil || p.Timezone == nil {
		return QueryHandle{}, errors.New("查询快照缺少历史、价格或时区")
	}
	p.PricingRevision, p.MainFingerprint, p.TZLabel = strings.Clone(p.PricingRevision), strings.Clone(p.MainFingerprint), strings.Clone(p.TZLabel)
	p.Agent = copyPointer(p.Agent)
	p.Warnings = slices.Clone(p.Warnings)
	for i := range p.Warnings {
		p.Warnings[i] = strings.Clone(p.Warnings[i])
	}
	p.RollupSelection = cloneSelection(p.RollupSelection)
	generation, err := p.Read.Generation(ctx)
	if err != nil {
		return QueryHandle{}, err
	}
	s := &Snapshot{
		id:         fmt.Sprintf("q%s-%d-g%d", namespace, sequence, generation),
		generation: generation, prepared: p, manager: m,
	}
	if err = s.prepareRows(ctx, previous); err != nil {
		return QueryHandle{}, err
	}
	if err = s.buildDrill(); err != nil {
		return QueryHandle{}, err
	}
	charge, err := s.retainedBytes()
	if err != nil {
		return QueryHandle{}, err
	}
	if err = ctx.Err(); err != nil {
		return QueryHandle{}, err
	}
	if err = m.admit(s, charge); err != nil {
		return QueryHandle{}, err
	}
	accepted = true
	return s.handle(), nil
}

func (m *Manager) admit(s *Snapshot, charge int) error {
	now := m.config.Clock()
	m.mu.Lock()
	// A canceled background lease must not turn an otherwise reclaimable
	// session into a foreground quota failure. Only join it under pressure.
	if job := m.warming; job != nil {
		job.cancel()
		if charge <= m.config.BudgetBytes && charge > m.config.BudgetBytes-m.used {
			m.mu.Unlock()
			<-job.done
			m.mu.Lock()
		}
	}
	if m.closed {
		m.mu.Unlock()
		return expired("查询注册表已经关闭")
	}
	// A single oversized snapshot cannot fit even if every idle session is removed.
	if charge > m.config.BudgetBytes {
		err := singleSessionQuotaError(charge, m.config.BudgetBytes)
		m.mu.Unlock()
		return err
	}
	released := m.expireLocked(now)
	for charge > m.config.BudgetBytes-m.used {
		key := m.oldestLocked(true)
		if key == "" {
			err := m.quotaError(charge)
			m.mu.Unlock()
			m.finishAll(released)
			return err
		}
		released = appendReleased(released, m.detachLocked(key))
	}
	for len(m.sessions) >= m.config.MaxActive {
		released = appendReleased(released, m.detachLocked(m.oldestLocked(false)))
	}
	if extra := partsBytes(s.parts); extra <= m.config.BudgetBytes-m.used-charge {
		charge += extra
	} else {
		s.parts = nil
	}
	for i, parts := range s.other {
		if extra := partsBytes(parts); extra <= m.config.BudgetBytes-m.used-charge {
			charge += extra
		} else {
			s.other[i] = nil
		}
	}
	s.refs, s.charge, s.lastUsed = 1, charge, now
	m.used += charge
	m.sessions[s.id] = s
	m.latest = s.id
	m.work.Add(1)
	m.mu.Unlock()
	m.finishAll(released)
	return nil
}

func (m *Manager) quotaError(charge int) error {
	if charge < 0 {
		return fmt.Errorf("%w（查询保留字节记账溢出）", ErrQueryBudget)
	}
	need := uint64(m.used) + uint64(charge)
	return queryBudgetError(fmt.Sprintf("查询保留数据 %s（本次 %s，已保留 %s，预算 %s，约合 %s MiB）："+
		"可减少同时进行的查询会话数，或稍后重试（闲置会话超过 %d 秒自动回收）；"+
		"缩小时间范围或在设置中停用暂不采集的来源目录也能降低保留量",
		displayQueryBytes(need), displayQueryBytes(uint64(charge)), displayQueryBytes(uint64(m.used)),
		displayQueryBytes(uint64(m.config.BudgetBytes)), strconv.FormatFloat(float64(need)/queryMiB, 'f', -1, 64), IdleTTL/time.Second))
}

type queryBudgetError string

func (e queryBudgetError) Error() string { return string(e) }
func (e queryBudgetError) Unwrap() error { return ErrQueryBudget }

const queryMiB = 1024 * 1024

func singleSessionQuotaError(charge, budget int) error {
	return queryBudgetError(fmt.Sprintf("查询保留数据 %s（约合 %.2f MiB）超出单会话预算 %s："+
		"可缩小时间范围后重试，或稍后重试等待闲置会话回收（不按要求截断数据）",
		displayQueryBytes(uint64(charge)), float64(charge)/queryMiB, displayQueryBytes(uint64(budget))))
}

func displayQueryBytes(n uint64) string {
	switch {
	case n >= queryMiB:
		return fmt.Sprintf("%.2f MiB（%d 字节）", float64(n)/queryMiB, n)
	case n >= 1024:
		return fmt.Sprintf("%.1f KiB（%d 字节）", float64(n)/1024, n)
	default:
		return fmt.Sprintf("%d 字节", n)
	}
}

func appendReleased(out []*Snapshot, s *Snapshot) []*Snapshot {
	if s != nil {
		return append(out, s)
	}
	return out
}

func (m *Manager) expireLocked(now time.Time) (released []*Snapshot) {
	for key, s := range m.sessions {
		if now.Sub(s.lastUsed) >= IdleTTL {
			released = appendReleased(released, m.detachLocked(key))
		}
	}
	return released
}

func (m *Manager) oldestLocked(reclaimableOnly bool) string {
	var key string
	var oldest time.Time
	for id, s := range m.sessions {
		if reclaimableOnly && s.refs != 1 {
			continue
		}
		if key == "" || s.lastUsed.Before(oldest) || s.lastUsed.Equal(oldest) && id < key {
			key, oldest = id, s.lastUsed
		}
	}
	return key
}

func (m *Manager) detachLocked(id string) *Snapshot {
	s := m.sessions[id]
	if s == nil {
		return nil
	}
	delete(m.sessions, id)
	if m.warming != nil && m.warming.id == id {
		m.warming.cancel()
	}
	return m.unrefLocked(s)
}

func (m *Manager) unrefLocked(s *Snapshot) *Snapshot {
	s.refs--
	if s.refs == 0 {
		m.used -= s.charge
		return s
	}
	return nil
}

func (m *Manager) finishAll(list []*Snapshot) {
	for _, s := range list {
		m.finish(s)
	}
}

func (m *Manager) finish(s *Snapshot) {
	if s != nil {
		m.recordClose(s.prepared.Read.Close())
		m.work.Done()
	}
}

func (m *Manager) recordClose(err error) {
	if err != nil {
		m.mu.Lock()
		m.closeErr = errors.Join(m.closeErr, err)
		m.mu.Unlock()
	}
}

func (m *Manager) WithSnapshot(id string, visit func(*Snapshot) error) error {
	return m.withSnapshot(id, true, visit)
}

func (m *Manager) withSnapshot(id string, touch bool, visit func(*Snapshot) error) error {
	now := m.config.Clock()
	m.mu.Lock()
	released := m.expireLocked(now)
	s := m.sessions[id]
	if s != nil {
		s.refs++
		if touch {
			s.lastUsed = now
		}
	}
	m.mu.Unlock()
	m.finishAll(released)
	if s == nil {
		return expired("查询会话不存在或已过期")
	}
	defer func() {
		m.mu.Lock()
		done := m.unrefLocked(s)
		m.mu.Unlock()
		m.finish(done)
	}()
	return visit(s)
}

func (m *Manager) Release(id string) bool {
	m.mu.Lock()
	_, present := m.sessions[id]
	done := m.detachLocked(id)
	m.mu.Unlock()
	m.finish(done)
	return present
}

// Close waits for in-flight callbacks and queries to release their transactions.
// Call it from outside a callback borrowed from this manager.
func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	var released []*Snapshot
	for id := range m.sessions {
		released = appendReleased(released, m.detachLocked(id))
	}
	m.mu.Unlock()
	m.finishAll(released)
	m.work.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closeErr
}

func (m *Manager) RetainedBytes() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.used
}

// Reserve a lazy-result delta only while this snapshot still has a live lease.
func (m *Manager) reserve(s *Snapshot, delta int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if delta < 0 || delta > m.config.BudgetBytes-m.used {
		return m.quotaError(delta)
	}
	m.used += delta
	s.charge += delta
	return nil
}

func expired(message string) error { return fmt.Errorf("%w: %s", ErrQueryExpired, message) }

func (s *Snapshot) buildRows(ctx context.Context) error {
	p := s.prepared
	window := history.RowWindow{App: p.Agent, DisabledApps: p.DisabledApps}
	if s.requests != nil {
		window.DisabledApps.Set(model.Qoder, true)
		window.DisabledApps.Set(model.QoderCN, true)
	}
	if p.Range.Kind() != "" && p.Range.Kind() != timeutil.RangeUnbounded {
		end := p.AsOf.Add(time.Nanosecond)
		window.End = &end
		if start, endExclusive, ok := p.Range.InstantBounds(); ok {
			window.Start = &start
			if endExclusive != nil && endExclusive.Before(end) {
				window.End = endExclusive
			}
		} else {
			// Coarse UTC bounds around civil dates preserve unusual midnight
			// folds or skipped days. Match makes the exact local-day decision.
			from, to := p.Range.DateBounds()
			if day, e := time.Parse(time.DateOnly, from); e == nil {
				start := day.Add(-24 * time.Hour)
				window.Start = &start
			}
			if day, e := time.Parse(time.DateOnly, to); e == nil {
				next := day.Add(48 * time.Hour)
				if next.Before(end) {
					window.End = &next
				}
			}
		}
	}
	err := p.Read.StreamQueryRows(ctx, window, func(row history.QueryRow) error {
		if p.Range.Kind() == "" || p.Range.Match(row.TS) {
			row.RecordID = strings.Clone(row.RecordID)
			s.rows = append(s.rows, rowIndex{QueryRow: row})
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortFunc(s.rows, compareIndex)
	s.numberTies()
	return ctx.Err()
}

func compareIndex(a, b rowIndex) int {
	if c := b.TS.Compare(a.TS); c != 0 {
		return c
	}
	if c := strings.Compare(b.RecordID, a.RecordID); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

func (s *Snapshot) numberTies() {
	for i := 1; i < len(s.rows); i++ {
		a, b := &s.rows[i], s.rows[i-1]
		a.sequence = 0
		if a.TS.Equal(b.TS) && a.RecordID == b.RecordID {
			a.sequence = b.sequence + 1
		}
	}
}

func copyPointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneSelection(v aggregate.RollupSelection) aggregate.RollupSelection {
	v.Contributions = slices.Clone(v.Contributions)
	for i := range v.Contributions {
		r := &v.Contributions[i]
		r.Day, r.SourceTZ, r.Model, r.Source = strings.Clone(r.Day), strings.Clone(r.SourceTZ), strings.Clone(r.Model), strings.Clone(r.Source)
		r.SourceCostUSD = copyPointer(r.SourceCostUSD)
	}
	v.CoveredDetail = slices.Clone(v.CoveredDetail)
	for i := range v.CoveredDetail {
		r := &v.CoveredDetail[i]
		r.Day, r.SourceTZ, r.ModelIdentity = strings.Clone(r.Day), strings.Clone(r.SourceTZ), strings.Clone(r.ModelIdentity)
		r.Since = copyPointer(r.Since)
	}
	v.Coverage.ConflictKinds = slices.Clone(v.Coverage.ConflictKinds)
	for i := range v.Coverage.ConflictKinds {
		v.Coverage.ConflictKinds[i] = strings.Clone(v.Coverage.ConflictKinds[i])
	}
	v.Coverage.TimezoneMismatch = cloneTextPointer(v.Coverage.TimezoneMismatch)
	v.Coverage.MultiBatchBoundary = cloneTextPointer(v.Coverage.MultiBatchBoundary)
	v.Coverage.LegacyBoundary = cloneTextPointer(v.Coverage.LegacyBoundary)
	return v
}

func cloneTextPointer(p *string) *string {
	if p == nil {
		return nil
	}
	cloned := strings.Clone(*p)
	return &cloned
}

type retained struct {
	n        int
	overflow bool
}

func (r *retained) add(parts ...int) {
	for _, n := range parts {
		if n < 0 || n > math.MaxInt-r.n {
			r.overflow = true
		} else {
			r.n += n
		}
	}
}

func (r *retained) slice(capacity int, size uintptr) {
	if size > math.MaxInt || size != 0 && capacity > math.MaxInt/int(size) {
		r.overflow = true
		return
	}
	r.add(capacity * int(size))
}

func (r retained) result() (int, error) {
	if r.overflow {
		return 0, fmt.Errorf("%w（查询保留字节记账溢出）", ErrQueryBudget)
	}
	return r.n, nil
}

func (s *Snapshot) retainedBytes() (int, error) {
	price, err := s.Pricing().RetainedBytes()
	if err != nil {
		return 0, err
	}
	selection, err := s.prepared.RollupSelection.RetainedBytes()
	if err != nil {
		return 0, err
	}
	var r retained
	p := s.prepared
	r.add(int(unsafe.Sizeof(Snapshot{})), int(unsafe.Sizeof(history.ReadSnapshot{})), int(unsafe.Sizeof(time.Location{})),
		price, selection, p.CollectionRetainedBytes, len(s.id), len(p.MainFingerprint),
		len(p.PricingRevision), len(p.TZLabel))
	if p.Agent != nil {
		r.add(int(unsafe.Sizeof(model.AgentKind(""))))
	}
	if from, to := p.Range.DateBounds(); from != "" || to != "" {
		perEndpoint := int(unsafe.Sizeof(time.Time{}))
		if from != "" {
			r.add(perEndpoint)
		}
		if to != "" {
			r.add(perEndpoint)
		}
	}
	if start, end, _, _, ok := p.Range.InstantDisplay(); ok {
		r.add(len(start), len(end))
		if _, exclusive, _ := p.Range.InstantBounds(); exclusive != nil {
			r.add(int(unsafe.Sizeof(time.Time{})))
		}
	}
	r.slice(cap(p.Warnings), unsafe.Sizeof(""))
	for _, warning := range p.Warnings {
		r.add(len(warning))
	}
	r.slice(cap(s.rows), unsafe.Sizeof(rowIndex{}))
	if s.requests != nil {
		n, err := s.requests.charge.result()
		if err != nil {
			return 0, err
		}
		r.add(n, int(unsafe.Sizeof(*s.requests)))
	}
	if s.resume != nil {
		// Reserve the eventual index at admission. Promotion must not fail
		// because other optional caches consumed the remaining budget.
		r.add(int(unsafe.Sizeof(dashboardResume{})), cap(s.resume.payload), s.resume.recordBytes,
			int(unsafe.Sizeof(rowIndex{})), maxTailRecordBytes)
		r.slice(s.resume.count, unsafe.Sizeof(rowIndex{}))
	}
	for _, row := range s.rows {
		r.add(len(row.RecordID))
	}
	r.slice(cap(s.drill), unsafe.Sizeof(drillRow{}))
	for i := range s.drill {
		s.drill[i].retainedBytes(&r)
	}
	return r.result()
}
