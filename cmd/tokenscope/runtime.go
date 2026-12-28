package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/logging"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/pricinghttp"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/shell/autostart"
	"github.com/ywltby/tokenscope/internal/shell/windowstate"
	"github.com/ywltby/tokenscope/internal/ui/views"
)

type appPaths struct {
	dir, home, settings, windowState string
	cfg                              *acceptance.Config
}

func resolveAppPaths(cfg *acceptance.Config) (appPaths, error) {
	p := appPaths{cfg: cfg}
	if cfg != nil {
		p.dir = filepath.Join(cfg.Root, "tokenscope")
	} else {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return p, errors.New("无法定位用户主目录")
		}
		p.home, p.dir = home, filepath.Join(home, ".tokenscope")
	}
	p.settings = filepath.Join(p.dir, "settings.toml")
	p.windowState = filepath.Join(p.dir, "window-state.json")
	return p, nil
}

func (p appPaths) isolationRoot() string {
	if p.cfg != nil {
		return p.cfg.Root
	}
	return ""
}

func (p appPaths) check(path string) error {
	if p.cfg == nil {
		return nil
	}
	_, err := p.cfg.CheckedPath(path)
	return err
}

func (p appPaths) checkSettings(path string) error {
	if err := p.check(path); err != nil {
		return err
	}
	if p.cfg != nil {
		return p.check(filepath.Join(filepath.Dir(path), "settings.json"))
	}
	return nil
}

type businessRuntime struct {
	probe                     *runtimeProbe
	ctx                       context.Context
	cancel                    context.CancelFunc
	paths                     appPaths
	base                      report.SummaryOptions
	service                   *report.Service
	logger                    *logging.Logging
	business                  views.Business
	aux                       *views.Auxiliary
	diagMu                    sync.Mutex
	diagnostics               []string
	stateMu                   sync.Mutex
	restored                  *windowstate.State
	stateSequence             uint64
	clockOpts                 atomic.Pointer[report.SummaryOptions]
	startupScan               chan string
	previewMu                 sync.Mutex
	started                   sync.Once
	stopStatus                func()
	sourceDiagnosticsRevision atomic.Uint64
	background                sync.WaitGroup
	collectWake, clockWake    chan struct{}
	importMu                  sync.Mutex
	importDB                  *history.DB
	importer                  *ccsimport.Importer
	stopping                  bool
}

// initializeRuntime is used exclusively as the consent gate's initializer.
// None of the operational dependencies are constructed by the preflight.
func initializeRuntime(ctx context.Context, p appPaths, invalidate func()) (*businessRuntime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.checkSettings(p.settings); err != nil {
		return nil, err
	}
	s, err := settings.LoadConsented(p.settings)
	if err != nil {
		return nil, err
	}
	probe, err := newRuntimeProbe(p.cfg)
	if err != nil {
		return nil, err
	}
	work, stop := context.WithCancel(ctx)
	r := &businessRuntime{probe: probe, ctx: work, cancel: stop, paths: p, collectWake: make(chan struct{}, 1), clockWake: make(chan struct{}, 1)}
	r.startupScan = make(chan string, 1)
	if err := acceptance.Record("business_init", nil); err != nil {
		stop()
		return nil, err
	}
	r.logger = logging.InitIn("desktop", p.dir, logging.Options{CheckFile: p.check})
	slog.SetDefault(r.logger.Logger)
	if r.logger.Status.Message != nil {
		r.diagnose("logging", *r.logger.Status.Message)
	}
	if _, err := settings.MigrateLegacyWebViewPrefs(p.settings, p.cfg); err != nil {
		r.diagnose("legacy preferences", err.Error())
	}
	env := discovery.CaptureStartupEnv()
	var dc discovery.Context
	if p.cfg != nil {
		dc = discovery.ContextForAcceptance(p.cfg.Root, env)
	} else {
		dc = discovery.ContextForHome(p.home, env)
		if cwd, e := os.Getwd(); e == nil {
			if _, e := settings.MigrateSourcePathsWith(p.settings, settings.SourceMigrationContext{Home: p.home, CWD: cwd}); e != nil {
				r.diagnose("source migration", e.Error())
			}
		}
	}
	if latest, err := settings.Load(p.settings); err == nil {
		s = latest
	} else {
		r.diagnose("settings", err.Error())
	}
	r.base = report.SummaryOptions{DataDir: p.dir, AcceptanceRoot: p.isolationRoot(), Discovery: &dc,
		HistoryPath: filepath.Join(p.dir, "history.db"), PricingIndexPath: filepath.Join(p.dir, "pricing-index.json"),
		PricingPaths: pricing.SourcePaths{External: filepath.Join(p.dir, "pricing.toml"),
			ModelsDev: filepath.Join(p.dir, "pricing-modelsdev.json"), OpenRouter: filepath.Join(p.dir, "pricing-openrouter.json")}}
	tracker := collectionstatus.New()
	r.service = report.NewService(report.ServiceConfig{Tracker: tracker, StartupHistory: r.showStartupPreview,
		Queries: query.Config{PrecomputeGroups: true}, CacheDashboard: true})
	spec, label := initialQuery(r.base, s)
	r.clockOpts.Store(&spec.Options)
	r.business.Initial, r.business.DrillLabel = spec, label
	r.business.Collection = tracker.Snapshot
	r.business.CollectLegacyIDE = func() {
		// The current dashboard filter only controls display. Saving the IDE
		// switch requests a separate collection, serialized by the report service.
		o, err := r.options(r.base)
		if err == nil && o.Settings.SourceConfig(model.AntigravityIDE).Enabled {
			agent := model.AntigravityIDE
			o.Agent = &agent
			o.Trigger, o.RequireNewRound = report.Manual, true
			_, _, err = r.service.CollectOnly(work, o)
		}
		if err != nil && work.Err() == nil {
			r.diagnose("legacy IDE collection", err.Error())
		}
	}
	r.business.StartupDiagnostics = r.diagnosticSnapshot
	r.business.OnQueryChange = func(o report.SummaryOptions) { r.clockOpts.Store(&o) }
	r.business.Dashboard = controller.New(controller.Deps{Context: work, Query: r, Initial: spec, Invalidate: invalidate, Published: r.dashboardPublished})
	r.business.Settings = controller.NewSettingsController(controller.SettingsDeps{
		Load: probe.settingsLoad(work, r.load), Save: r.saveSettings, ResetSource: func(agent model.AgentKind) error {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			if err := p.checkSettings(p.settings); err != nil {
				return err
			}
			err := settings.ResetSourceToDefault(p.settings, agent)
			if err == nil {
				signal(r.collectWake)
			}
			return err
		}, Invalidate: invalidate,
	})
	<-r.business.Settings.Refresh()
	r.business.Resources = controller.NewResources(controller.ResourcesDeps{
		Context:          work,
		ReadSourceStatus: r.readSourceStatus,
		ReadPricingStatus: func(ctx context.Context) (pricing.PricingStatus, error) {
			if probe.name == "pricing-status-error" {
				if err := probe.reject("pricing-status-fail", "pricing_status_rejected", "Synthetic pricing status failure"); err != nil {
					return pricing.PricingStatus{}, err
				}
			}
			if err := ctx.Err(); err != nil {
				return pricing.PricingStatus{}, err
			}
			for _, path := range []string{r.base.PricingPaths.External, r.base.PricingPaths.ModelsDev, r.base.PricingPaths.OpenRouter} {
				if err := p.check(path); err != nil {
					return pricing.PricingStatus{}, err
				}
			}
			return pricing.LoadStatus(r.base.PricingPaths), nil
		},
		PricingContext: func(ctx context.Context) (context.Context, error) {
			s, err := r.load()
			if err != nil {
				return ctx, errors.New("无法读取代理设置，已跳过本次价格同步")
			}
			return pricinghttp.WithProxy(ctx, s.Proxy), nil
		},
		SyncModelsDev: func(ctx context.Context) (modelsdev.SyncReport, error) {
			out, err := modelsdev.Sync(ctx, r.base.PricingPaths.ModelsDev)
			r.logSync("models.dev", out.Count, err)
			return out, err
		},
		SyncOpenRouter: func(ctx context.Context) (openrouter.SyncReport, error) {
			out, err := openrouter.Sync(ctx, r.base.PricingPaths.OpenRouter)
			r.logSync("OpenRouter", out.Count, err)
			return out, err
		},
		Invalidate: invalidate,
	})
	ccsPath, err := ccsimport.DefaultSourcePath()
	if err != nil {
		r.diagnose("CCS", err.Error())
	}
	var autoStatus func(context.Context) (bool, error)
	var autoSet func(context.Context, bool) error
	if exe, err := os.Executable(); err == nil {
		start, err := autostart.New(exe, p.cfg)
		if err != nil {
			r.diagnose("autostart", err.Error())
		} else {
			if err := start.Migrate(); err != nil {
				r.diagnose("autostart migration", err.Error())
			}
			autoStatus = func(context.Context) (bool, error) { return start.Status() }
			autoSet = func(_ context.Context, on bool) error { return start.Set(on) }
		}
	} else {
		r.diagnose("autostart", err.Error())
	}
	r.aux = views.NewAuxiliary(views.AuxiliaryOptions{Context: work, Invalidate: invalidate,
		ReadCache: func(ctx context.Context) (report.CacheInfo, error) { return r.service.CacheStats(ctx, r.base) },
		RefreshUsage: func(ctx context.Context) error {
			o, err := r.options(r.base)
			if err != nil {
				return err
			}
			o.Trigger, o.RequireNewRound = report.Manual, true
			_, _, err = r.service.CollectOnly(ctx, o)
			return err
		},
		Rebuild: func(ctx context.Context) error {
			o, err := r.options(r.base)
			if err != nil {
				return err
			}
			o.Trigger = report.Manual
			return r.service.Rescan(ctx, o)
		},
		ReadPaths: r.activePaths,
		ReadPriceTable: func(ctx context.Context) (report.PricingView, error) {
			if probe.name == "pricing-view-gate" {
				if err := probe.wait(ctx, "pricing-view-hold", "pricing_view_waiting"); err != nil {
					return report.PricingView{}, err
				}
			}
			return report.PricingViewFor(ctx, r.base)
		},
		ReadAutostart: autoStatus, SetAutostart: autoSet,
		CCSPath: ccsPath, PricingPath: r.base.PricingPaths.External, OpenPath: r.openPricing,
		PreviewCCS: func(ctx context.Context, zone string) (ccsimport.ImportPreview, error) {
			if ccsPath == "" {
				return ccsimport.ImportPreview{}, errors.New("无法定位 CCS 来源数据库")
			}
			i, err := r.getImporter(ctx)
			if err != nil {
				return ccsimport.ImportPreview{}, err
			}
			return i.Preview(ctx, ccsPath, ccsimport.PreviewOptions{SourceDayTimezone: zone, AcceptanceRoot: p.isolationRoot(), MaxSourceBytes: 1 << 30})
		},
		CommitCCS: func(ctx context.Context, id string, policy history.RollupConflictPolicy, overlap bool) (ccsimport.ImportReport, error) {
			i, err := r.getImporter(ctx)
			if err != nil {
				return ccsimport.ImportReport{}, err
			}
			out, err := i.Commit(ctx, id, policy, overlap)
			if err == nil {
				r.business.Dashboard.NotifyUsageUpdated(out.GenerationAfter)
			}
			return out, err
		},
		DiscardCCS: func(id string) {
			r.importMu.Lock()
			defer r.importMu.Unlock()
			if r.importer != nil {
				r.importer.Discard(id)
			}
		},
	})
	r.business.Auxiliary = r.aux
	r.stopStatus = tracker.RegisterObserver(func(status collectionstatus.Status) {
		r.observeCollectionStatus(status, invalidate)
	})
	err = p.check(p.windowState)
	if err == nil {
		r.restored, err = windowstate.Load(p.windowState)
	}
	if err != nil {
		r.diagnose("window state", err.Error())
	}
	return r, nil
}

func (r *businessRuntime) readSourceStatus(ctx context.Context) ([]report.SourceStatus, error) {
	if r.probe != nil && r.probe.name == "source-status-error" {
		if err := r.probe.reject("source-status-fail", "source_status_rejected", "Synthetic source status failure"); err != nil {
			return nil, err
		}
	}
	o, err := r.options(r.base)
	if err != nil {
		return nil, err
	}
	return r.service.SourceStatuses(ctx, o)
}

func (r *businessRuntime) observeCollectionStatus(status collectionstatus.Status, invalidate func()) {
	if r.ctx.Err() != nil || (status.DataDir != "" && status.DataDir != r.paths.dir) {
		return
	}
	if invalidate != nil {
		invalidate()
	}
	if status.Phase != collectionstatus.Succeeded {
		return
	}
	// File registrations may change without advancing the usage generation.
	// LoadCache only queues work while the collector still holds its gate.
	r.aux.LoadCache()
	if status.Changed && status.LatestGeneration != nil {
		r.business.Dashboard.NotifyUsageUpdated(*status.LatestGeneration)
	}
	change := status.SourceDiagnosticsChange
	if change == nil || change.DataDir != r.paths.dir {
		return
	}
	for seen := r.sourceDiagnosticsRevision.Load(); change.Revision > seen; seen = r.sourceDiagnosticsRevision.Load() {
		if r.sourceDiagnosticsRevision.CompareAndSwap(seen, change.Revision) {
			// The collector still owns its gate. The resource controller
			// starts or queues a read without waiting for it here.
			r.business.Resources.ReadSourceStatus()
			return
		}
	}
}

func (r *businessRuntime) start() {
	r.started.Do(func() {
		r.business.Resources.ReadPricingStatus()
		r.business.Resources.ReadSourceStatus()
		r.aux.LoadCache()
		r.aux.LoadAutostart()
		r.business.Dashboard.Refresh(controller.RefreshStartup)
		r.background.Go(r.collectLoop)
		r.background.Go(r.priceLoop)
		r.background.Go(r.clockLoop)
		r.logger.Logger.Info("原生业务运行时已就绪")
	})
}

func (r *businessRuntime) close() {
	r.cancel()
	if r.stopStatus != nil {
		r.stopStatus()
	}
	r.business.Dashboard.Close()
	// A preview replacement that started before cancellation owns its file
	// until AtomicWrite has returned.
	r.previewMu.Lock()
	r.previewMu.Unlock()
	r.aux.WaitForCache()
	r.background.Wait()
	r.importMu.Lock()
	r.stopping = true
	if r.importDB != nil {
		_ = r.importDB.Close()
	}
	r.importMu.Unlock()
	if err := r.service.Close(); err != nil {
		r.logger.Logger.Warn("关闭历史服务失败", "error", err)
	}
	_ = r.logger.Close()
}

func (r *businessRuntime) diagnose(component, message string) {
	r.diagMu.Lock()
	r.diagnostics = append(r.diagnostics, component+": "+message)
	r.diagMu.Unlock()
	r.logger.Logger.Warn("启动诊断", "component", component, "detail", message)
	_ = acceptance.Record("startup_diagnostics", map[string]any{"component": component, "detail": message})
}

func (r *businessRuntime) diagnosticSnapshot() []string {
	r.diagMu.Lock()
	defer r.diagMu.Unlock()
	return slices.Clone(r.diagnostics)
}

func (r *businessRuntime) persistState(seq uint64, state windowstate.State) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if seq < r.stateSequence {
		return
	}
	r.stateSequence = seq
	if err := r.paths.check(r.paths.windowState); err != nil {
		r.logger.Logger.Warn("保存窗口状态失败", "error", err)
		return
	}
	if err := windowstate.Save(r.paths.windowState, state); err != nil {
		r.logger.Logger.Warn("保存窗口状态失败", "error", err)
	}
}

func (r *businessRuntime) load() (settings.Settings, error) {
	if err := r.paths.checkSettings(r.paths.settings); err != nil {
		return settings.Settings{}, err
	}
	return settings.Load(r.paths.settings)
}

func (r *businessRuntime) saveSettings(mutate func(*settings.Settings) error) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := r.paths.checkSettings(r.paths.settings); err != nil {
		return err
	}
	changed := false
	err := settings.Update(r.paths.settings, func(s *settings.Settings) error {
		before, _ := settings.ResolveCollectIntervalSecs(s.CollectIntervalSecs)
		if err := mutate(s); err != nil {
			return err
		}
		after, _ := settings.ResolveCollectIntervalSecs(s.CollectIntervalSecs)
		changed = before != after
		return nil
	})
	if err == nil && changed {
		signal(r.collectWake)
	}
	return err
}

func (r *businessRuntime) options(o report.SummaryOptions) (report.SummaryOptions, error) {
	s, err := r.load()
	if err != nil {
		return o, err
	}
	o.Settings = s
	return o, nil
}

func (r *businessRuntime) QueryBegin(ctx context.Context, o report.SummaryOptions, collect bool) (query.QueryHandle, error) {
	o, err := r.options(o)
	if err != nil {
		return query.QueryHandle{}, err
	}
	if collect {
		// Only a dashboard refresh requests forced collection. A
		// scheduled run may have finished reading before the user clicked.
		o.Trigger, o.RequireNewRound = report.Manual, true
	}
	result, err := r.service.QueryBegin(ctx, o, collect)
	if err == nil && r.probe != nil && r.probe.name == "expired-query" {
		err = acceptance.Record("query_began", map[string]any{"id": result.QueryID})
	}
	return result, err
}
func (r *businessRuntime) QuerySummary(ctx context.Context, id string) (report.SummaryReport, error) {
	return r.service.QuerySummary(ctx, id)
}
func (r *businessRuntime) QueryEvents(ctx context.Context, id string, f query.EventFilter) (query.EventList, error) {
	// Expire the reused query and its one automatic replacement. The
	// acceptance scenario must then recover through the native Retry action.
	if r.probe != nil && r.probe.name == "expired-query" && f.Model != nil && f.Before == nil && r.probe.expired.Add(1) <= 2 {
		if !r.service.Release(id) {
			return query.EventList{}, errors.New("isolated query probe lost its live snapshot")
		}
		if err := acceptance.Record("query_expired", map[string]any{"id": id}); err != nil {
			return query.EventList{}, err
		}
	}
	return r.service.QueryEvents(ctx, id, f)
}
func (r *businessRuntime) QueryEventsWithLegacyModel(ctx context.Context, id string, f query.EventFilter) (query.EventList, error) {
	return r.service.QueryEventsWithLegacyModel(ctx, id, f)
}
func (r *businessRuntime) Release(id string) bool { return r.service.Release(id) }

func (r *businessRuntime) activePaths(ctx context.Context) ([]views.SourcePath, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := r.load()
	if err != nil {
		return nil, err
	}
	resolved := discovery.Resolve(*r.base.Discovery, s)
	var out []views.SourcePath
	for _, path := range resolved.Roots {
		if path.EffectiveEnabled && !path.HiddenByDefaultMissing() {
			out = append(out, views.SourcePath{App: string(path.App), Path: path.DisplayPath})
		}
	}
	return out, nil
}

func (r *businessRuntime) getImporter(ctx context.Context) (*ccsimport.Importer, error) {
	r.importMu.Lock()
	defer r.importMu.Unlock()
	if r.stopping {
		return nil, errors.New("TokenScope 正在退出")
	}
	if r.importer != nil {
		return r.importer, nil
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := r.paths.check(r.base.HistoryPath + suffix); err != nil {
			return nil, err
		}
	}
	d, err := history.Open(ctx, r.base.HistoryPath)
	if err != nil {
		return nil, err
	}
	r.importDB, r.importer = d, ccsimport.NewImporter(d)
	return r.importer, nil
}

func (r *businessRuntime) openPricing(path string) error {
	if path != r.base.PricingPaths.External {
		return errors.New("非应用外置价格路径")
	}
	if err := acceptance.RecordPath("open_pricing_file", path, nil); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		_, err = f.WriteString("# TokenScope 外置价格表\n# 价格单位为 USD / 1M token，未配置的模型保持未知。\n")
		err = errors.Join(err, f.Close())
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	recorded, err := acceptance.RecordOpener(path)
	if err != nil || recorded {
		return err
	}
	if r.paths.cfg != nil {
		return errors.New("验收打开文件需要隔离记录模式")
	}
	return mygo.Shell.OpenPath(path)
}

func (r *businessRuntime) logSync(source string, count uint64, err error) {
	if err != nil {
		r.logger.Logger.Warn("价格同步失败", "source", source, "error", err)
		return
	}
	r.logger.Logger.Info("价格同步完成", "source", source, "models", count)
}

func initialQuery(base report.SummaryOptions, s settings.Settings) (controller.QuerySpec, string) {
	for _, app := range model.AgentKinds() {
		base.DisabledApps.Set(app, !s.SourceConfig(app).Enabled)
	}
	base.By = aggregate.ByDay
	base.Rollups = report.RollupsAuto
	tz := timeutil.EffectiveTimezone(s.Timezone)
	base.Timezone = &tz
	spec := controller.QuerySpec{Options: base}
	limit := 200
	spec.Events.Limit = &limit
	if s.UI == nil || s.UI.ViewFilters == nil {
		return spec, ""
	}
	f := s.UI.ViewFilters
	switch by := aggregate.GroupBy(f.By); by {
	case aggregate.ByDay, aggregate.ByModel, aggregate.ByProject, aggregate.ByAgent:
		spec.Options.By = by
	}
	disabledSelection := false
	if id, err := model.ParseAgentKind(f.Agent); err == nil {
		disabledSelection = base.DisabledApps.Contains(id)
		if !disabledSelection {
			spec.Options.Agent = &id
		}
	}
	if report.RollupsMode(f.RollupsMode) == report.DetailOnly {
		spec.Options.Rollups = report.DetailOnly
	}
	if p := f.Preset; p != nil {
		opts := timeutil.QueryRangeOptions{}
		switch p.Kind {
		case "days":
			switch p.Days {
			case 1, 7, 14, 30:
				opts.Days = &p.Days
			}
		case "rolling":
			if p.Hours == 24 {
				opts.RollingHours = &p.Hours
			}
		case "custom":
			opts.StartAt = &p.Start
			if p.End == "now" {
				opts.UntilNow = true
			} else {
				opts.EndAt = &p.End
			}
		}
		loc, _, _ := timeutil.ResolveTZ(spec.Options.Timezone)
		if loc != nil {
			if _, err := timeutil.ResolveQueryRange(opts, time.Now(), loc); err == nil {
				spec.Options.Range = opts
			}
		}
	}
	if d := f.Drill; !disabledSelection && d != nil && d.Key != "" {
		switch d.Type {
		case "model":
			spec.Events.Model = &d.Key
			spec.LegacyModel = f.ModelKeyVersion == nil || *f.ModelKeyVersion != 1
		case "project":
			spec.Events.Project = &d.Key
		case "day":
			if _, err := time.Parse(time.DateOnly, d.Key); err != nil {
				return spec, ""
			}
			spec.Events.Day = &d.Key
		default:
			return spec, ""
		}
		if d.Label != "" {
			return spec, d.Label
		}
		return spec, d.Key
	}
	return spec, ""
}
