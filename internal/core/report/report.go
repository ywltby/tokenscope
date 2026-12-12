// Package report connects source collection, the application history and
// immutable query sessions. Callers supply the application-owned data root.
package report

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

type Trigger = collectionstatus.Trigger

const (
	Startup = collectionstatus.Startup
	Manual  = collectionstatus.Manual
	Auto    = collectionstatus.Auto
)

type RollupsMode string

const (
	RollupsAuto RollupsMode = "auto"
	DetailOnly  RollupsMode = "detail_only"
)

type SummaryOptions struct {
	DataDir, AcceptanceRoot, HistoryPath, LegacyCachePath, PricingIndexPath string
	PricingPaths                                                            pricing.SourcePaths
	LegacyMaxBytes                                                          int64
	SourcePlans                                                             []SourcePlan
	Discovery                                                               *discovery.Context
	Settings                                                                settings.Settings
	By                                                                      aggregate.GroupBy
	Agent                                                                   *model.AgentKind
	Timezone                                                                *string
	Range                                                                   timeutil.QueryRangeOptions
	Rollups                                                                 RollupsMode
	AsOf                                                                    time.Time
	Trigger                                                                 Trigger
	Refresh                                                                 bool
	// RequireNewRound waits for the collection gate without joining an older
	// flight. Unlike Refresh, it still reuses unchanged file checkpoints.
	RequireNewRound   bool
	resetFingerprints bool
}

type SummaryReport struct {
	QueryID              string                   `json:"query_id"`
	PricingRevision      string                   `json:"pricing_revision"`
	Timezone             string                   `json:"timezone"`
	By                   aggregate.GroupBy        `json:"by"`
	Groups               []aggregate.Group        `json:"groups"`
	Totals               aggregate.Group          `json:"totals"`
	Sources              []SourceReport           `json:"sources"`
	Warnings             []string                 `json:"warnings"`
	ZCodeDiagnostics     []SourceFault            `json:"-"`
	ZCodeRuntimeRevision uint64                   `json:"-"`
	RollupCoverage       aggregate.RollupCoverage `json:"rollup_coverage"`
	GeneratedAt          string                   `json:"generated_at"`
	Range                *query.RangeView         `json:"range"`
}

type ServiceConfig struct {
	Queries query.Config
	Tracker *collectionstatus.Tracker
	Clock   func() time.Time
}

type preparedSummary struct {
	by         aggregate.GroupBy
	agent      model.AgentKind
	collection *CollectionSnapshot
}

type recentCollection struct {
	key   string
	agent model.AgentKind
	value *CollectionSnapshot
}

type collectionFlight struct {
	done    chan struct{}
	result  *CollectionSnapshot
	err     error
	waiters int
}

type Service struct {
	queries *query.Manager
	tracker *collectionstatus.Tracker
	prices  pricing.Loader
	now     func() time.Time
	resolve func(*string) (*time.Location, string, error)

	mu       sync.Mutex
	history  map[string]*history.DB
	closed   bool
	flightMu sync.Mutex
	flights  map[string]*collectionFlight
	recent   recentCollection // guarded by collectionGate

	// The latest ZCode states and their revisions are guarded by mu. Frozen
	// queries only need to order runtime faults, not source discovery.
	zcodeStatusDir         string
	zcodeDiscovery         SourceStatus
	zcodeObservedDiscovery *SourceStatus // a status read that differed from the last collection
	zcodeFaults            []SourceFault
	zcodeRuntimeRevision   uint64
	zcodeNoticeRevision    uint64
}

// Serializes source state and the Antigravity projection-to-pin interval.
// A cancelled waiter never enters collection or publishes tracker state.
var collectionGate = make(chan struct{}, 1)

func NewService(cfg ServiceConfig) *Service {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Tracker == nil {
		cfg.Tracker = collectionstatus.Global()
	}
	return &Service{queries: query.NewManager(cfg.Queries), tracker: cfg.Tracker, now: cfg.Clock, resolve: timeutil.ResolveTZ,
		history: make(map[string]*history.DB), flights: make(map[string]*collectionFlight)}
}

func (s *Service) Tracker() *collectionstatus.Tracker { return s.tracker }

func (s *Service) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	err := s.queries.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, db := range s.history {
		err = errors.Join(err, db.Close())
		delete(s.history, k)
	}
	return err
}

func optionPath(path, dataDir, base string) string {
	if path != "" {
		return path
	}
	return filepath.Join(dataDir, base)
}

func (opts SummaryOptions) withSourceScope() (SummaryOptions, error) {
	if opts.Discovery != nil && opts.Discovery.AcceptanceRoot != "" {
		if opts.AcceptanceRoot != "" && !strings.EqualFold(opts.AcceptanceRoot, opts.Discovery.AcceptanceRoot) {
			return opts, errors.New("报告与来源计划的验收隔离根不一致")
		}
		opts.AcceptanceRoot = opts.Discovery.AcceptanceRoot
	}
	if opts.Discovery != nil && opts.Discovery.Env.AcceptanceIsolated && opts.AcceptanceRoot == "" {
		return opts, errors.New("验收报告缺少已隔离的来源根")
	}
	if opts.AcceptanceRoot != "" && opts.Discovery != nil && opts.Discovery.AcceptanceRoot == "" && opts.SourcePlans == nil {
		return opts, errors.New("验收报告不能使用未隔离的来源计划")
	}
	return opts, nil
}

func (opts SummaryOptions) withPaths() (SummaryOptions, error) {
	if strings.TrimSpace(opts.DataDir) == "" {
		return opts, errors.New("报告需要显式指定 TokenScope 数据目录")
	}
	opts, err := opts.withSourceScope()
	if err != nil {
		return opts, err
	}
	opts.HistoryPath = optionPath(opts.HistoryPath, opts.DataDir, "history.db")
	opts.LegacyCachePath = optionPath(opts.LegacyCachePath, opts.DataDir, "cache.db")
	opts.PricingIndexPath = optionPath(opts.PricingIndexPath, opts.DataDir, "pricing-index.json")
	opts.PricingPaths.External = optionPath(opts.PricingPaths.External, opts.DataDir, "pricing.toml")
	opts.PricingPaths.ModelsDev = optionPath(opts.PricingPaths.ModelsDev, opts.DataDir, "pricing-modelsdev.json")
	opts.PricingPaths.OpenRouter = optionPath(opts.PricingPaths.OpenRouter, opts.DataDir, "pricing-openrouter.json")
	if opts.AcceptanceRoot != "" {
		for _, path := range []string{opts.HistoryPath, opts.HistoryPath + "-wal", opts.HistoryPath + "-shm", opts.HistoryPath + "-journal",
			opts.LegacyCachePath, opts.PricingIndexPath, opts.PricingPaths.External, opts.PricingPaths.ModelsDev, opts.PricingPaths.OpenRouter} {
			if err := checkOwnedFixturePath(path, opts.AcceptanceRoot); err != nil {
				return opts, err
			}
		}
	} else if err := os.MkdirAll(opts.DataDir, 0700); err != nil {
		return opts, err
	}
	return opts, nil
}

func (s *Service) openHistory(ctx context.Context, path string) (*history.DB, error) {
	key := normalizePathKey(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("报告服务已关闭")
	}
	if db := s.history[key]; db != nil {
		return db, nil
	}
	db, err := history.OpenWithClock(ctx, path, s.now)
	if err == nil {
		s.history[key] = db
	}
	return db, err
}

func (s *Service) QueryBegin(ctx context.Context, opts SummaryOptions, collect bool) (query.QueryHandle, error) {
	var err error
	opts, err = opts.withPaths()
	if err != nil {
		return query.QueryHandle{}, err
	}
	if opts.By == "" {
		opts.By = aggregate.ByDay
	}
	if opts.Trigger == "" {
		opts.Trigger = Manual
	}
	if opts.AsOf.IsZero() {
		opts.AsOf = s.now().UTC()
	}
	loc, label, err := s.resolve(opts.Timezone)
	if err != nil {
		return query.QueryHandle{}, err
	}
	rng, err := timeutil.ResolveQueryRange(opts.Range, opts.AsOf, loc)
	if err != nil {
		return query.QueryHandle{}, err
	}
	return s.queries.Begin(ctx, func(call context.Context) (query.Prepared, error) {
		p, err := s.pinCollection(call, opts, collect)
		if err != nil {
			return query.Prepared{}, err
		}
		rollups, err := p.read.DailyRollups(call, opts.Agent)
		if err != nil {
			_ = p.read.Close()
			return query.Prepared{}, err
		}
		selection, err := selectRollups(call, p.read, rollups, opts.By, rng, label, opts.Agent, opts.Rollups, p.collection.Pricing)
		if err != nil {
			_ = p.read.Close()
			return query.Prepared{}, err
		}
		return query.Prepared{Read: p.read, Pricing: p.collection.Pricing, PricingRevision: p.collection.PricingRevision,
			MainFingerprint: p.collection.SourceFingerprint, AsOf: opts.AsOf, Timezone: loc, TZLabel: label, Range: rng, Agent: opts.Agent,
			Auto: opts.Trigger == Auto, Warnings: p.collection.warningMessages(opts.Agent), RollupSelection: selection,
			Collection: preparedSummary{by: opts.By, agent: collectionAgent(opts.Agent), collection: p.collection}, CollectionRetainedBytes: collectionBytes(p.collection)}, nil
	})
}

type pinnedCollection struct {
	read       *history.ReadSnapshot
	collection *CollectionSnapshot
}

func (s *Service) pinCollection(ctx context.Context, opts SummaryOptions, collect bool) (pinnedCollection, error) {
	if !collect || opts.Refresh || opts.RequireNewRound {
		return s.pinCollectionAlone(ctx, opts, collect)
	}
	key, _ := collectionKey(opts, fmt.Sprintf("%q|%q|%q|%q|%q|%d", opts.PricingPaths.External,
		opts.PricingPaths.ModelsDev, opts.PricingPaths.OpenRouter, opts.PricingIndexPath, opts.LegacyCachePath, opts.LegacyMaxBytes))
	key += "|agent:" + collectionAgent(opts.Agent).String()
	s.flightMu.Lock()
	if running := s.flights[key]; running != nil {
		running.waiters++
		s.flightMu.Unlock()
		select {
		case <-ctx.Done():
			return pinnedCollection{}, ctx.Err()
		case <-running.done:
			if running.err != nil {
				return pinnedCollection{}, running.err
			}
		}
		if result, err := s.pinFollower(ctx, opts, running.result); err != nil || result.read != nil {
			return result, err
		}
		// A distinct writer won the race before this follower pinned history.
		// Build a coherent collection against that newer generation.
		return s.pinCollectionAlone(ctx, opts, true)
	}
	flight := &collectionFlight{done: make(chan struct{})}
	s.flights[key] = flight
	s.flightMu.Unlock()
	var result pinnedCollection
	var err error
	defer func() {
		s.flightMu.Lock()
		flight.result, flight.err = result.collection, err
		if flight.result == nil && flight.err == nil {
			flight.err = errors.New("采集线程异常退出")
		}
		delete(s.flights, key)
		close(flight.done)
		s.flightMu.Unlock()
	}()
	result, err = s.pinCollectionAlone(ctx, opts, true)
	return result, err
}

func (s *Service) pinFollower(ctx context.Context, opts SummaryOptions, current *CollectionSnapshot) (pinnedCollection, error) {
	select {
	case collectionGate <- struct{}{}:
		defer func() { <-collectionGate }()
	case <-ctx.Done():
		return pinnedCollection{}, ctx.Err()
	}
	db, err := s.openHistory(ctx, opts.HistoryPath)
	if err != nil {
		return pinnedCollection{}, err
	}
	read, err := db.ReadSnapshot(context.WithoutCancel(ctx))
	if err != nil {
		return pinnedCollection{}, err
	}
	generation, err := read.Generation(ctx)
	if err != nil || generation != current.Generation {
		return pinnedCollection{}, errors.Join(err, read.Close())
	}
	return pinnedCollection{read: read, collection: current}, nil
}

func (s *Service) pinCollectionAlone(ctx context.Context, opts SummaryOptions, collect bool) (pinnedCollection, error) {
	select {
	case collectionGate <- struct{}{}:
		defer func() { <-collectionGate }()
	case <-ctx.Done():
		return pinnedCollection{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return pinnedCollection{}, err
	}
	var run *collectionstatus.Run
	start := func() *collectionstatus.Run {
		if run == nil {
			run = s.tracker.BeginRun(opts.Trigger)
		}
		return run
	}
	defer func() {
		if run != nil {
			run.Close()
		}
	}()
	if collect || opts.Refresh {
		start()
	}
	db, err := s.openHistory(ctx, opts.HistoryPath)
	if err != nil {
		start().FinishError(err.Error())
		return pinnedCollection{}, err
	}
	if opts.resetFingerprints {
		if _, err := db.ResetFingerprints(ctx); err != nil {
			start().FinishError(err.Error())
			return pinnedCollection{}, err
		}
	}
	prices := s.prices.LoadCached(opts.PricingPaths, opts.PricingIndexPath)
	key, needsSourceCheck := collectionKey(opts, prices.Signature)
	gen, err := db.Generation(ctx)
	if err != nil {
		start().FinishError(err.Error())
		return pinnedCollection{}, err
	}
	current := s.recent.value
	requestedAgent := collectionAgent(opts.Agent)
	covered := s.recent.agent == "" || s.recent.agent == requestedAgent
	if collect || opts.Refresh || current == nil || key != s.recent.key || !covered || gen != current.Generation || current.RetryRequired || needsSourceCheck || !prices.Cacheable {
		tracker := start()
		if err := acceptance.Record("collect_round_start", nil); err != nil {
			tracker.FinishError(err.Error())
			return pinnedCollection{}, err
		}
		legacy, err := migrateLegacy(ctx, db, opts.LegacyCachePath, opts.LegacyMaxBytes)
		if err != nil {
			tracker.FinishError(err.Error())
			return pinnedCollection{}, err
		}
		current, err = collectSources(ctx, db, opts, prices, opts.AsOf)
		if err != nil {
			tracker.FinishError(err.Error())
			return pinnedCollection{}, err
		}
		var diagnosticChange *collectionstatus.ZCodeDiagnosticsChange
		if includeAgent(opts.Agent, model.ZCode) {
			diagnosticChange = s.updateZCodeDiagnostics(opts.DataDir, current)
		}
		if legacy != "" {
			current.Warnings = append(current.Warnings, CollectionWarning{Message: legacy})
		}
		tracker.FinishSuccessWithZCodeDiagnostics(current.Generation, current.Changed, len(current.Warnings) != 0, diagnosticChange)
		if prices.Cacheable {
			s.recent = recentCollection{key: key, agent: requestedAgent, value: current}
		}
	}
	// The query lifetime is owned by the session, not by the request context.
	read, err := db.ReadSnapshot(context.WithoutCancel(ctx))
	if err != nil {
		return pinnedCollection{}, err
	}
	return pinnedCollection{read: read, collection: current}, nil
}

func (s *Service) updateZCodeDiagnostics(dataDir string, current *CollectionSnapshot) *collectionstatus.ZCodeDiagnosticsChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	scopeChanged := dataDir != s.zcodeStatusDir
	runtimeChanged := scopeChanged || !slices.Equal(s.zcodeFaults, current.zcodeFaults)
	discoveryChanged := scopeChanged || !s.zcodeDiscovery.sameDiscovery(current.zcodeDiscovery) ||
		(s.zcodeObservedDiscovery != nil && !s.zcodeObservedDiscovery.sameDiscovery(current.zcodeDiscovery))
	if runtimeChanged {
		s.zcodeRuntimeRevision++
		s.zcodeFaults = slices.Clone(current.zcodeFaults)
	}
	if discoveryChanged {
		s.zcodeDiscovery = current.zcodeDiscovery
	}
	current.zcodeDiscovery = SourceStatus{} // Discovery never belongs to a frozen query.
	current.zcodeRuntimeRevision = s.zcodeRuntimeRevision
	if !runtimeChanged && !discoveryChanged {
		return nil
	}
	s.zcodeStatusDir = dataDir
	s.zcodeObservedDiscovery = nil // The new notice supersedes older status observations.
	s.zcodeNoticeRevision++
	return &collectionstatus.ZCodeDiagnosticsChange{DataDir: dataDir, Revision: s.zcodeNoticeRevision}
}

func (s *Service) observeZCodeDiscovery(ctx context.Context, dataDir string, noticeRevision uint64, status SourceStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || dataDir != s.zcodeStatusDir || noticeRevision != s.zcodeNoticeRevision {
		return
	}
	// A notice can originate from a status read between two collections that
	// saw identical roots. Keep that discrepancy until it is reconciled.
	if s.zcodeDiscovery.sameDiscovery(status) {
		s.zcodeObservedDiscovery = nil
	} else {
		status.Diagnostics = slices.Clone(status.Diagnostics)
		s.zcodeObservedDiscovery = &status
	}
}

func collectionKey(opts SummaryOptions, priceSignature string) (string, bool) {
	var key strings.Builder
	part := func(s string) { key.WriteString(strconv.Itoa(len(s))); key.WriteByte(':'); key.WriteString(s) }
	part(opts.HistoryPath)
	part(priceSignature)
	part(opts.AcceptanceRoot)
	var needsSourceCheck bool
	resolved := resolvedSources(opts)
	for _, row := range resolved.Roots {
		part(row.App.String())
		part(row.DiscoveryPath())
		part(row.MappingPath)
		part(fmt.Sprint(row.SelectedForCollection()))
		// A root can stay ineligible while its warning changes. Cache reuse
		// must freeze the resolved diagnostics as well as the parse scope.
		fault, _ := activeRootConflict(row)
		part(fault.Path)
		part(fault.Peer)
		if (row.App == model.AntigravityCLI || row.App == model.ZCode) && row.SelectedForCollection() && includeAgent(opts.Agent, row.App) {
			needsSourceCheck = true
		}
	}
	return key.String(), needsSourceCheck
}

func collectionAgent(agent *model.AgentKind) model.AgentKind {
	if agent == nil {
		return ""
	}
	return *agent
}

func collectionBytes(c *CollectionSnapshot) int {
	n := int(unsafe.Sizeof(*c)) + len(c.PricingRevision) + len(c.SourceFingerprint) + 64
	n += cap(c.Sources) * int(unsafe.Sizeof(SourceReport{}))
	n += cap(c.Warnings) * int(unsafe.Sizeof(CollectionWarning{}))
	n += cap(c.zcodeFaults) * int(unsafe.Sizeof(SourceFault{}))
	for _, fault := range c.zcodeFaults {
		n += len(fault.Path) + len(fault.Peer) + len(fault.Unit)
	}
	for _, s := range c.Sources {
		n += len(s.Agent)
	}
	for _, w := range c.Warnings {
		n += len(w.Agent) + len(w.Message) + 16
	}
	return n
}

func copyRollupCoverage(c aggregate.RollupCoverage) aggregate.RollupCoverage {
	if c.TimezoneMismatch != nil {
		v := *c.TimezoneMismatch
		c.TimezoneMismatch = &v
	}
	if c.LegacyBoundary != nil {
		v := *c.LegacyBoundary
		c.LegacyBoundary = &v
	}
	if c.MultiBatchBoundary != nil {
		v := *c.MultiBatchBoundary
		c.MultiBatchBoundary = &v
	}
	c.ConflictKinds = slices.Clone(c.ConflictKinds)
	return c
}

func (s *Service) QuerySummary(ctx context.Context, id string) (result SummaryReport, err error) {
	err = s.queries.WithSnapshot(id, func(snapshot *query.Snapshot) error {
		state, ok := snapshot.Collection().(preparedSummary)
		if !ok {
			return errors.New("查询会话缺少汇总上下文")
		}
		p, zone := snapshot.Pricing(), snapshot.Timezone()
		agg := aggregate.NewState(state.by, zone, p)
		rollups := snapshot.RollupSelection()
		agg.SetCoveredDetail(rollups.CoveredDetail)
		if err := snapshot.ForEachSummary(ctx, agg.PushEvent); err != nil {
			return err
		}
		for _, row := range rollups.Contributions {
			if err := agg.PushRollup(row); err != nil {
				return err
			}
		}
		finished, err := agg.Finish()
		if err != nil {
			return err
		}
		sources := []SourceReport{}
		for _, source := range state.collection.Sources {
			if state.agent == "" || source.Agent == state.agent {
				sources = append(sources, source)
			}
		}
		var zcodeDiagnostics []SourceFault
		var zcodeRuntimeRevision uint64
		if state.agent == "" || state.agent == model.ZCode {
			zcodeDiagnostics = slices.Clone(state.collection.zcodeFaults)
			zcodeRuntimeRevision = state.collection.zcodeRuntimeRevision
		}
		result = SummaryReport{ZCodeDiagnostics: zcodeDiagnostics, ZCodeRuntimeRevision: zcodeRuntimeRevision, QueryID: id, PricingRevision: state.collection.PricingRevision, Timezone: snapshot.TZLabel(), By: finished.By,
			Groups: finished.Groups, Totals: finished.Totals, Sources: sources, Warnings: snapshot.Warnings(),
			RollupCoverage: copyRollupCoverage(rollups.Coverage), GeneratedAt: snapshot.AsOfText(), Range: snapshot.RangeView()}
		return nil
	})
	return result, err
}

func (s *Service) Summary(ctx context.Context, opts SummaryOptions) (SummaryReport, error) {
	h, err := s.QueryBegin(ctx, opts, true)
	if err != nil {
		return SummaryReport{}, err
	}
	return s.QuerySummary(ctx, h.QueryID)
}

func (s *Service) QueryEvents(ctx context.Context, id string, f query.EventFilter) (query.EventList, error) {
	return s.queries.Events(ctx, id, f)
}

func (s *Service) QueryEventsWithLegacyModel(ctx context.Context, id string, f query.EventFilter) (query.EventList, error) {
	return s.queries.EventsWithLegacyModel(ctx, id, f)
}

func (s *Service) Release(id string) bool { return s.queries.Release(id) }

func (s *Service) CollectOnly(ctx context.Context, opts SummaryOptions) (uint64, bool, error) {
	resolved, err := opts.withPaths()
	if err != nil {
		return 0, false, err
	}
	if resolved.AsOf.IsZero() {
		resolved.AsOf = s.now().UTC()
	}
	if resolved.Trigger == "" {
		resolved.Trigger = Manual
	}
	p, err := s.pinCollection(ctx, resolved, true)
	if err != nil {
		return 0, false, err
	}
	return p.collection.Generation, p.collection.Changed, p.read.Close()
}
