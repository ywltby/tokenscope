// Package report connects source collection, the application history and
// immutable query sessions. Callers supply the application-owned data root.
package report

import (
	"context"
	"encoding/json"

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
	DisabledApps                                                            model.DisabledApps
	Timezone                                                                *string
	Range                                                                   timeutil.QueryRangeOptions
	Rollups                                                                 RollupsMode
	AsOf                                                                    time.Time
	Trigger                                                                 Trigger
	Refresh                                                                 bool
	// RequireNewRound waits for the collection gate without joining an older
	// flight. Unlike Refresh, it still reuses unchanged file checkpoints.
	RequireNewRound bool
	// CollectedGeneration identifies a just-completed scan that requested
	// this automatic refresh. A timer tick or a filter change has no receipt.
	CollectedGeneration uint64
	// RegroupFrom identifies the displayed generation on a dimension-only
	// change. A successful scan of an empty database can have generation 0.
	RegroupFrom       *uint64
	resetFingerprints bool
}

type SummaryReport struct {
	HistoryOnly             bool                     `json:"-"`
	MiMoDiagnostics         []SourceFault            `json:"-"`
	MiMoRuntimeRevision     uint64                   `json:"-"`
	QueryID                 string                   `json:"query_id"`
	PricingRevision         string                   `json:"pricing_revision"`
	Timezone                string                   `json:"timezone"`
	By                      aggregate.GroupBy        `json:"by"`
	Groups                  []aggregate.Group        `json:"groups"`
	Totals                  aggregate.Group          `json:"totals"`
	Sources                 []SourceReport           `json:"sources"`
	Warnings                []string                 `json:"warnings"`
	AmbiguousClaudeProxies  uint64                   `json:"ambiguous_claude_proxies,omitempty"`
	warningSources          []warningOwners          // indices in Warnings owned by live source discovery
	ZCodeDiagnostics        []SourceFault            `json:"-"`
	ZCodeRuntimeRevision    uint64                   `json:"-"`
	QoderDiagnostics        []SourceFault            `json:"-"`
	QoderRuntimeRevision    uint64                   `json:"-"`
	QoderCNDiagnostics      []SourceFault            `json:"-"`
	QoderCNRuntimeRevision  uint64                   `json:"-"`
	OpenCodeDiagnostics     []SourceFault            `json:"-"`
	OpenCodeRuntimeRevision uint64                   `json:"-"`
	RollupCoverage          aggregate.RollupCoverage `json:"rollup_coverage"`
	GeneratedAt             string                   `json:"generated_at"`
	Range                   *query.RangeView         `json:"range"`
}

// DataGroups excludes the compatibility footer shared with Totals.
func (r SummaryReport) DataGroups() []aggregate.Group { return aggregate.DataGroups(r.Groups) }

func (r *SummaryReport) UnmarshalJSON(raw []byte) error {
	type wire SummaryReport
	var decoded wire
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	aggregate.RestoreFooter(decoded.Groups, decoded.Totals)
	*r = SummaryReport(decoded)
	return nil
}

type ServiceConfig struct {
	Queries        query.Config
	Tracker        *collectionstatus.Tracker
	Clock          func() time.Time
	CacheDashboard bool
	// StartupHistory runs before indexing, outside the collection gate. The
	// handle describes the frozen inputs, with no live ID or cursor yet.
	StartupHistory func(SummaryOptions, query.QueryHandle)
}

type preparedSummary struct {
	historyOnly    bool
	pendingProxies uint64
	agent          model.AgentKind
	collection     *CollectionSnapshot
	warningSources []warningOwners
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
	startupHistory func(SummaryOptions, query.QueryHandle)
	cacheDashboard bool
	queries        *query.Manager
	tracker        *collectionstatus.Tracker
	prices         pricing.Loader
	now            func() time.Time
	resolve        func(*string) (*time.Location, string, error)

	mu       sync.Mutex
	history  map[string]*history.DB
	closed   bool
	flightMu sync.Mutex
	flights  map[string]*collectionFlight
	recent   recentCollection // guarded by collectionGate

	// Guarded by mu. Only the runtime ZCode revision enters a query.
	sourceStates map[string]*sourceDiagnostics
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
	return &Service{queries: query.NewManager(cfg.Queries), tracker: cfg.Tracker, now: cfg.Clock, resolve: timeutil.ResolveTZ, startupHistory: cfg.StartupHistory,
		cacheDashboard: cfg.CacheDashboard, history: make(map[string]*history.DB), sourceStates: make(map[string]*sourceDiagnostics), flights: make(map[string]*collectionFlight)}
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
		if p.historyOnly && s.startupHistory != nil {
			gen, err := p.read.Generation(call)
			if err != nil {
				_ = p.read.Close()
				return query.Prepared{}, err
			}
			s.startupHistory(opts, query.QueryHandle{Generation: gen, PricingRevision: p.collection.PricingRevision,
				Timezone: label, Range: query.NewRangeView(rng)})
		}
		apps := history.QueryApps{Agent: opts.Agent, Disabled: opts.DisabledApps}
		var balance model.BigTokenCounts
		if apps.Includes(model.OpenCode) && rng.Kind() == timeutil.RangeUnbounded && opts.Rollups != DetailOnly {
			var conflict string
			balance, conflict, err = p.read.OpenCodeBalance(call)
			if err != nil {
				_ = p.read.Close()
				return query.Prepared{}, err
			}
			if conflict != "" {
				local := *p.collection
				local.Warnings = slices.Clone(local.Warnings)
				local.openCodeFaults = slices.Clone(local.openCodeFaults)
				local.addOpenCodeFault(conflict, FaultOpenCodeCoverage)
				p.collection = &local
			}
		}
		rollups, err := p.read.DailyRollups(call, apps)
		if err != nil {
			_ = p.read.Close()
			return query.Prepared{}, err
		}
		var selectCoverage func() (aggregate.RollupSelection, error)
		reuseCoverage := false
		if len(rollups) > 0 && opts.Rollups != DetailOnly {
			selectCoverage = func() (aggregate.RollupSelection, error) {
				return selectRollups(call, p.read, rollups, opts.By, rng, label, opts.Agent, opts.Rollups, p.collection.Pricing)
			}
			// A day grouping excludes foreign source zones even when an
			// all-time model/project grouping accepts them.
			reuseCoverage = rng.Kind() == timeutil.RangeUnbounded && !slices.ContainsFunc(rollups, func(r history.StoredRollup) bool { return r.SourceTZ != label })
		}
		var pending uint64
		if apps.Includes(model.ClaudeCode) {
			pending, err = p.read.PendingClaudeProxies(call)
			if err != nil {
				_ = p.read.Close()
				return query.Prepared{}, err
			}
		}
		warnings, sources := p.collection.warningMessages(opts.Agent)
		retained := collectionBytes(p.collection) + cap(sources)*int(unsafe.Sizeof(warningOwners{}))
		return query.Prepared{Read: p.read, Pricing: p.collection.Pricing, PricingRevision: p.collection.PricingRevision,
			MainFingerprint: p.collection.SourceFingerprint, AsOf: opts.AsOf, Timezone: loc, TZLabel: label, Range: rng, Agent: opts.Agent, DisabledApps: opts.DisabledApps,
			By: opts.By, Auto: opts.Trigger == Auto, Warnings: warnings, PrefetchSummary: true,
			CacheDashboard:  s.cacheDashboard && p.cacheablePrices && opts.Rollups != DetailOnly,
			OpenCodeBalance: balance, SelectRollups: selectCoverage, ReuseRollups: reuseCoverage,
			Collection:              preparedSummary{agent: collectionAgent(opts.Agent), collection: p.collection, warningSources: sources, pendingProxies: pending, historyOnly: p.historyOnly},
			CollectionRetainedBytes: retained}, nil
	})
}

type pinnedCollection struct {
	read            *history.ReadSnapshot
	collection      *CollectionSnapshot
	historyOnly     bool
	cacheablePrices bool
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
			run = s.tracker.BeginRunFor(opts.Trigger, opts.DataDir)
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
	// Only a cold dashboard read may precede discovery. Keep empty databases
	// on the regular collection path, including first-time legacy migration.
	if opts.Trigger == Startup && !collect && !opts.Refresh {
		read, err := db.ReadSnapshot(context.WithoutCancel(ctx))
		if err != nil {
			return pinnedCollection{}, err
		}
		found, err := read.HasStoredUsage(ctx)
		if err == nil && found {
			current := &CollectionSnapshot{Pricing: prices.Pricing, PricingRevision: prices.Signature}
			for _, w := range prices.Warnings() {
				current.Warnings = append(current.Warnings, CollectionWarning{Message: w})
			}
			return pinnedCollection{read: read, collection: current, historyOnly: true, cacheablePrices: prices.Cacheable}, nil
		}
		if err = errors.Join(err, read.Close()); err != nil {
			return pinnedCollection{}, err
		}
		collect = true
	}
	key, needsSourceCheck := collectionKey(opts, prices.Signature)
	gen, err := db.Generation(ctx)
	if err != nil {
		start().FinishError(err.Error())
		return pinnedCollection{}, err
	}
	current := s.recent.value
	requestedAgent := collectionAgent(opts.Agent)
	covered := s.recent.agent == "" || s.recent.agent == requestedAgent
	// Do not reopen live WAL sources just to display the round that read
	// them. A changed root, price, generation or incomplete scan still wins.
	if (opts.Trigger == Auto && opts.CollectedGeneration != 0 && opts.CollectedGeneration == gen) ||
		(opts.Trigger == Manual && !opts.RequireNewRound && opts.RegroupFrom != nil && *opts.RegroupFrom == gen) {
		needsSourceCheck = false
	}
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
		diagnosticChange := s.updateSourceDiagnostics(opts.DataDir, current)
		if legacy != "" {
			current.Warnings = append(current.Warnings, CollectionWarning{Message: legacy})
		}
		tracker.FinishSuccessWithSourceDiagnostics(current.Generation, current.Changed, len(current.Warnings) != 0, diagnosticChange)
		if prices.Cacheable {
			s.recent = recentCollection{key: key, agent: requestedAgent, value: current}
		}
	}
	// The query lifetime is owned by the session, not by the request context.
	read, err := db.ReadSnapshot(context.WithoutCancel(ctx))
	if err != nil {
		return pinnedCollection{}, err
	}
	return pinnedCollection{read: read, collection: current, cacheablePrices: prices.Cacheable}, nil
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
		if (row.App == model.AntigravityCLI || row.App == model.ZCode || row.App == model.MiMo || row.App == model.OpenCode || isQoderAgent(row.App)) && row.SelectedForCollection() && includeAgent(opts.Agent, row.App) {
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
	n += cap(c.mimoFaults) * int(unsafe.Sizeof(SourceFault{}))
	for _, fault := range c.mimoFaults {
		n += len(fault.Path) + len(fault.Peer) + len(fault.Unit)
	}
	n += cap(c.zcodeFaults) * int(unsafe.Sizeof(SourceFault{}))
	for _, fault := range c.zcodeFaults {
		n += len(fault.Path) + len(fault.Peer) + len(fault.Unit)
	}
	for _, fault := range [][]SourceFault{c.qoderFaults, c.qoderCNFaults, c.openCodeFaults} {
		n += cap(fault) * int(unsafe.Sizeof(SourceFault{}))
		for _, item := range fault {
			n += len(item.Path) + len(item.Peer) + len(item.Unit) + len(item.WarningText)
		}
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
		rollups := snapshot.RollupSelection()
		finished, err := snapshot.Aggregate(ctx)
		if err != nil {
			return err
		}
		result = SummaryReport{HistoryOnly: state.historyOnly, QueryID: id, PricingRevision: state.collection.PricingRevision, Timezone: snapshot.TZLabel(), By: finished.By,
			Groups: finished.Groups, Totals: finished.Totals, Warnings: snapshot.Warnings(), warningSources: state.warningSources,
			RollupCoverage: copyRollupCoverage(rollups.Coverage), GeneratedAt: snapshot.AsOfText(), Range: snapshot.RangeView()}
		result.setSources(state.collection, state.agent)
		result.AmbiguousClaudeProxies = state.pendingProxies
		return nil
	})
	return result, err
}

func (r *SummaryReport) setSources(c *CollectionSnapshot, agent model.AgentKind) {
	r.Sources = []SourceReport{}
	for _, source := range c.Sources {
		if agent == "" || source.Agent == agent {
			r.Sources = append(r.Sources, source)
		}
	}
	if agent == "" || agent == model.ZCode {
		r.ZCodeDiagnostics = slices.Clone(c.zcodeFaults)
		r.ZCodeRuntimeRevision = c.zcodeRuntimeRevision
	}
	if agent == "" || agent == model.MiMo {
		r.MiMoDiagnostics = slices.Clone(c.mimoFaults)
		r.MiMoRuntimeRevision = c.mimoRuntimeRevision
	}
	if agent == "" || agent == model.Qoder {
		r.QoderDiagnostics = slices.Clone(c.qoderFaults)
		r.QoderRuntimeRevision = c.qoderRuntimeRevision
	}
	if agent == "" || agent == model.QoderCN {
		r.QoderCNDiagnostics = slices.Clone(c.qoderCNFaults)
		r.QoderCNRuntimeRevision = c.qoderCNRuntimeRevision
	}
	if agent == "" || agent == model.OpenCode {
		r.OpenCodeDiagnostics = slices.Clone(c.openCodeFaults)
		r.OpenCodeRuntimeRevision = c.openCodeRuntimeRevision
	}
}

// WithSources fills in startup diagnostics without replacing an unchanged
// transaction. The caller checks the query ID, generation and pricing revision.
func (r SummaryReport) WithSources(c *CollectionSnapshot, agent *model.AgentKind) SummaryReport {
	r.setSources(c, collectionAgent(agent))
	r.Warnings, r.warningSources = c.warningMessages(agent)
	r.HistoryOnly = false
	return r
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

func (s *Service) WarmGroups(ctx context.Context, id string) <-chan struct{} {
	return s.queries.WarmGroups(ctx, id)
}

func (s *Service) CollectOnly(ctx context.Context, opts SummaryOptions) (uint64, bool, error) {
	c, err := s.CollectSnapshot(ctx, opts)
	if c == nil {
		return 0, false, err
	}
	return c.Generation, c.Changed, err
}

// CollectSnapshot returns the read-only metadata of this exact round.
func (s *Service) CollectSnapshot(ctx context.Context, opts SummaryOptions) (*CollectionSnapshot, error) {
	resolved, err := opts.withPaths()
	if err != nil {
		return nil, err
	}
	if resolved.AsOf.IsZero() {
		resolved.AsOf = s.now().UTC()
	}
	if resolved.Trigger == "" {
		resolved.Trigger = Manual
	}
	p, err := s.pinCollection(ctx, resolved, true)
	if err != nil {
		return nil, err
	}
	return p.collection, p.read.Close()
}
