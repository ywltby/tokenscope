package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
	"github.com/ywltby/tokenscope/internal/ui/views"
)

func TestZCodeDiagnosticRecoveryNotifiesRuntimePages(t *testing.T) {
	r, tt, path, _ := newRuntimeSourceWitness(t)
	before := busyRuntimeSource(t, r, tt, path)
	awaitRuntimeRead(t, r.business.Dashboard.LoadMore())
	paged := r.business.Dashboard.Snapshot()
	if len(paged.Events.Rows) != 4 || paged.Events.Total != 6 {
		t.Fatalf("test needs an already paged, continuable snapshot: %+v", paged.Events)
	}
	cursor := paged.Events.Rows[3].Cursor
	row := paged.Events.Rows[3].RowID
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Data sources")
	assertRuntimeBusyNotice(t, tt, true)
	clickRuntimeSourceWitness(t, tt, "Summary")
	assertRuntimeBusyNotice(t, tt, true)

	releaseRuntimeSource(t, before)
	r.collectScheduled()
	round := r.business.Collection()
	if round.Phase != collectionstatus.Succeeded || round.Trigger == nil || *round.Trigger != report.Auto || round.Changed ||
		round.LatestGeneration == nil || *round.LatestGeneration != paged.Query.Generation {
		t.Fatalf("the production timer tick did not complete with unchanged generation: %+v", round)
	}
	awaitRuntimeRecovery(t, r, before.revision)
	assertRuntimeBusyNotice(t, tt, false)
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Data sources")
	assertRuntimeBusyNotice(t, tt, false)
	clickRuntimeSourceWitness(t, tt, "Summary")
	recovered := r.business.Dashboard.Snapshot()
	if recovered.Query.QueryID != paged.Query.QueryID || recovered.Query.Generation != paged.Query.Generation ||
		recovered.RefreshHint || len(recovered.Events.Rows) != 4 || recovered.Events.Rows[3].Cursor != cursor ||
		recovered.Events.Rows[3].RowID != row || recovered.Summary.Totals.Requests != 6 {
		t.Fatalf("diagnostic-only recovery replaced frozen query or page: old=%+v new=%+v", paged.Query, recovered)
	}
	awaitRuntimeRead(t, r.business.Dashboard.LoadMore())
	last := r.business.Dashboard.Snapshot()
	if last.EventsError != nil || last.Events.QueryID != paged.Query.QueryID || len(last.Events.Rows) != 6 {
		t.Fatalf("the old continuation was lost: %+v", last.Events)
	}
}

func TestZCodeManualDiagnosticRecoveryNotifiesSettingsAfterOldRead(t *testing.T) {
	r, tt, path, _ := newRuntimeSourceWitness(t)
	before := busyRuntimeSource(t, r, tt, path)
	old := r.business.Dashboard.Snapshot()
	// This is the ordering of a manual refresh whose read of source status
	// finishes before its request to the collection service.
	awaitRuntimeRead(t, r.business.Resources.ReadSourceStatus())
	releaseRuntimeSource(t, before)
	awaitRuntimeRead(t, r.business.Dashboard.Refresh(controller.RefreshManual))
	fresh := r.business.Dashboard.Snapshot()
	if fresh.Summary.ZCodeRuntimeRevision <= before.revision || fresh.Query.Generation != old.Query.Generation ||
		fresh.Summary.Totals.Requests != old.Summary.Totals.Requests {
		t.Fatalf("manual query did not recover with unchanged usage: %+v", fresh.Summary)
	}
	assertRuntimeBusyNotice(t, tt, false)
	awaitRuntimeRecovery(t, r, before.revision)
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Data sources")
	assertRuntimeBusyNotice(t, tt, false)
}

func TestZCodeManualRecoveryDiscardsInflightSourceRead(t *testing.T) {
	control := newRuntimeSourceReadControl()
	r, tt, path, _ := newRuntimeSourceWitness(t, control.attach)
	wrongType := filepath.Join(r.paths.cfg.Root, "codebuddy-diagnostic-file")
	if err := os.WriteFile(wrongType, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.saveSettings(func(s *settings.Settings) error {
		cfg := settings.DefaultSourceConfig()
		cfg.AdditionalPaths = []settings.AdditionalSourcePath{{Path: wrongType, Enabled: true}}
		s.Sources.CodeBuddyCLI = &cfg
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := busyRuntimeSource(t, r, tt, path)
	control.active.Store(true)
	oldDone := r.business.Resources.ReadSourceStatus()
	oldRead := control.next(t)
	if !slices.ContainsFunc(oldRead.rows, hasRuntimeBusyFault) {
		t.Fatalf("old read did not actually see the occupied database: %+v", oldRead.rows)
	}
	releaseRuntimeSource(t, before)
	// The query must complete even though the old status read is held.
	awaitRuntimeRead(t, r.business.Dashboard.Refresh(controller.RefreshManual))
	oldRead.reply <- errors.New("stale status read must not publish")
	freshRead := control.next(t)
	if state := r.business.Resources.SourceSnapshot(); !state.Loading || state.ReadError != nil {
		t.Fatalf("the stale read published instead of queuing a follow-up: %+v", state)
	}
	freshRead.reply <- nil
	awaitRuntimeRead(t, oldDone)
	awaitRuntimeRecovery(t, r, before.revision)
	assertRuntimeBusyNotice(t, tt, false)
	assertRuntimeCodeBuddyNotice(t, tt)
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Data sources")
	assertRuntimeBusyNotice(t, tt, false)
	assertRuntimeCodeBuddyNotice(t, tt)
	control.assertIdle(t, r)
}

func TestZCodeRuntimeStatusReadsOnlyNewScopedRevisionsAndRetries(t *testing.T) {
	control := newRuntimeSourceReadControl()
	r, _, path, stop := newRuntimeSourceWitness(t, control.attach)
	awaitRuntimeRead(t, r.business.Resources.ReadSourceStatus())
	control.active.Store(true)
	busy := holdRuntimeSource(t, path)
	r.collectScheduled()
	occupied := r.business.Collection()
	if occupied.ZCodeDiagnosticsChange == nil || occupied.Changed {
		t.Fatalf("same-usage busy transition did not carry a diagnostic change: %+v", occupied)
	}
	busy.revision = occupied.ZCodeDiagnosticsChange.Revision
	control.next(t).reply <- nil
	awaitRuntimeSourceIdle(t, r)
	if row := runtimeZCodeStatus(r); !hasRuntimeBusyFault(row) || row.ZCodeRuntimeRevision != busy.revision {
		t.Fatalf("busy transition did not reach the runtime source state: %+v", row)
	}
	r.observeCollectionStatus(occupied, nil)
	control.assertIdle(t, r)
	r.collectScheduled()
	if round := r.business.Collection(); round.ZCodeDiagnosticsChange != nil {
		t.Fatalf("repeated busy result emitted another diagnostic change: %+v", round)
	}
	control.assertIdle(t, r)

	opts, err := r.options(r.base)
	if err != nil {
		t.Fatal(err)
	}
	app := model.CodeBuddyCLI
	opts.Agent, opts.Trigger = &app, report.Manual
	if _, _, err := r.service.CollectOnly(r.ctx, opts); err != nil {
		t.Fatal(err)
	}
	if round := r.business.Collection(); round.ZCodeDiagnosticsChange != nil {
		t.Fatalf("collection filtered to another app replayed ZCode status: %+v", round)
	}
	control.assertIdle(t, r)
	opts.Agent = nil
	opts.Discovery = &discovery.Context{AcceptanceRoot: opts.AcceptanceRoot, Env: discovery.StartupEnv{AcceptanceIsolated: true}}
	opts.DataDir = filepath.Join(r.paths.cfg.Root, "other-store")
	if err := os.Mkdir(opts.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	opts.HistoryPath = filepath.Join(opts.DataDir, "history.db")
	if _, _, err := r.service.CollectOnly(r.ctx, opts); err != nil {
		t.Fatal(err)
	}
	if round := r.business.Collection(); round.ZCodeDiagnosticsChange == nil || round.ZCodeDiagnosticsChange.DataDir != opts.DataDir {
		t.Fatalf("a different scope did not report its own change: %+v", round)
	}
	control.assertIdle(t, r)

	releaseRuntimeSource(t, busy)
	// A real new observation must still refresh usage independently of the
	// diagnostic read, even when that read fails.
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), `INSERT INTO model_usage VALUES
('new-request','synthetic','runtime-zcode-new',1796169600007,'completed',40,3,0,0);`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	r.collectScheduled()
	readErr := errors.New("synthetic source status read failure")
	control.next(t).reply <- readErr
	awaitRuntimeSourceIdle(t, r)
	awaitRuntimeSourceCondition(t, "usage notification", func() bool {
		d := r.business.Dashboard.Snapshot()
		return !d.Busy && d.Summary.Totals.Requests == 7
	})
	if s := r.business.Resources.SourceSnapshot(); !errors.Is(s.ReadError, readErr) || !slices.ContainsFunc(s.Rows, hasRuntimeBusyFault) {
		t.Fatalf("failed status read lost old diagnostic evidence or Retry: %+v", s)
	}
	r.collectScheduled()
	control.assertIdle(t, r)
	retry := r.business.Resources.ReadSourceStatus()
	control.next(t).reply <- nil
	awaitRuntimeRead(t, retry)
	awaitRuntimeRecovery(t, r, busy.revision)
	if s := r.business.Resources.SourceSnapshot(); s.ReadError != nil {
		t.Fatalf("explicit status retry did not clear the failure: %+v", s)
	}

	held := holdRuntimeSource(t, path)
	r.collectScheduled()
	control.next(t)
	stop()
	awaitRuntimeRead(t, control.canceled)
	awaitRuntimeSourceIdle(t, r)
	if row := runtimeZCodeStatus(r); hasRuntimeBusyFault(row) {
		t.Fatalf("a cancelled read published after runtime shutdown: %+v", row)
	}
	releaseRuntimeSource(t, held)
}

func newRuntimeSourceWitness(t *testing.T, setup ...func(*businessRuntime)) (*businessRuntime, *ui.Tester, string, func()) {
	t.Helper()
	root := testutil.RecycledTempDir(t)
	cfg, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	p, err := resolveAppPaths(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.dir, 0700); err != nil {
		t.Fatal(err)
	}
	en := "en"
	if err := settings.Update(p.settings, func(s *settings.Settings) error {
		s.Language = &en
		s.PriceAutoSync = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "sources", "zcode", "cli", "db", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), `
CREATE TABLE model_usage (id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER,
	status TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
	cache_creation_input_tokens INTEGER);
WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n < 6)
INSERT INTO model_usage SELECT 'request-' || n, 'synthetic', 'runtime-zcode-' || n,
	1796169600000 + n, 'completed', 40, 3, 0, 0 FROM nums;`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	var r *businessRuntime
	previousLogger := slog.Default()
	gate := privacy.NewGate(privacy.Options[views.Business]{
		SettingsPath: p.settings, CheckSettingsPath: p.checkSettings,
		Initialize: func(ctx context.Context) (*views.Business, error) {
			var err error
			r, err = initializeRuntime(ctx, p, func() {})
			if err != nil {
				return nil, err
			}
			return &r.business, nil
		},
	})
	if _, err := gate.Accept(t.Context()); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() { r.close(); slog.SetDefault(previousLogger) })
	t.Cleanup(stop)
	for _, configure := range setup {
		configure(r)
	}
	limit := 2
	r.business.Initial.Events.Limit = &limit
	awaitRuntimeRead(t, r.business.Dashboard.SetQuery(r.business.Initial))
	if got := r.business.Dashboard.Snapshot(); got.SummaryError != nil || got.EventsError != nil ||
		got.Summary.Totals.Requests != 6 || len(got.Events.Rows) != 2 {
		t.Fatalf("could not read initial runtime fixture: %+v", got)
	}
	view := views.NewRoot(views.RootOptions{Context: t.Context(), Gate: gate})
	tt := ui.NewTesterWith(view.Render, 1280, 820, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
	tt.SetLocale("en")
	return r, tt, path, stop
}

type runtimeBusySource struct {
	writer   *os.File
	revision uint64
}

func busyRuntimeSource(t *testing.T, r *businessRuntime, tt *ui.Tester, path string) *runtimeBusySource {
	t.Helper()
	state := holdRuntimeSource(t, path)
	awaitRuntimeRead(t, r.business.Dashboard.Refresh(controller.RefreshManual))
	awaitRuntimeRead(t, r.business.Resources.ReadSourceStatus())
	row := runtimeZCodeStatus(r)
	state.revision = row.ZCodeRuntimeRevision
	if state.revision == 0 || !hasRuntimeBusyFault(row) {
		t.Fatalf("writable fixture handle did not produce busy status: %+v", row)
	}
	assertRuntimeBusyNotice(t, tt, true)
	return state
}

func holdRuntimeSource(t *testing.T, path string) *runtimeBusySource {
	t.Helper()
	writer, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	state := &runtimeBusySource{writer: writer}
	t.Cleanup(func() {
		if state.writer != nil {
			_ = state.writer.Close()
		}
	})
	return state
}

func releaseRuntimeSource(t *testing.T, state *runtimeBusySource) {
	t.Helper()
	if err := state.writer.Close(); err != nil {
		t.Fatal(err)
	}
	state.writer = nil
}

func runtimeZCodeStatus(r *businessRuntime) report.SourceStatus {
	for _, row := range r.business.Resources.SourceSnapshot().Rows {
		if row.Agent == model.ZCode {
			return row
		}
	}
	return report.SourceStatus{}
}

func hasRuntimeBusyFault(row report.SourceStatus) bool {
	return slices.ContainsFunc(row.Diagnostics, func(f report.SourceFault) bool { return f.Kind == report.FaultZCodeBusy })
}

func awaitRuntimeRecovery(t *testing.T, r *businessRuntime, older uint64) {
	t.Helper()
	awaitRuntimeSourceCondition(t, "source status after unchanged-usage recovery", func() bool {
		row := runtimeZCodeStatus(r)
		return row.ZCodeRuntimeRevision > older && !hasRuntimeBusyFault(row) && !r.business.Resources.SourceSnapshot().Loading
	})
}

func awaitRuntimeSourceIdle(t *testing.T, r *businessRuntime) {
	t.Helper()
	awaitRuntimeSourceCondition(t, "source status read to finish", func() bool { return !r.business.Resources.SourceSnapshot().Loading })
}

func awaitRuntimeSourceCondition(t *testing.T, description string, settled func() bool) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if settled() {
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", description)
		}
	}
}

func awaitRuntimeRead(t *testing.T, done <-chan struct{}) {
	t.Helper()
	if done == nil {
		t.Fatal("runtime operation was not started")
	}
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("runtime operation did not finish")
	}
}

func clickRuntimeSourceWitness(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	if err := tt.Click(label); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
}

func assertRuntimeBusyNotice(t *testing.T, tt *ui.Tester, want bool) {
	t.Helper()
	tt.Frame()
	if _, ok := tt.Find("Expand notices"); ok {
		clickRuntimeSourceWitness(t, tt, "Expand notices")
	}
	if got := slices.ContainsFunc(tt.Texts(), func(text string) bool { return strings.Contains(text, "ZCode database is busy") }); got != want {
		t.Fatalf("rendered ZCode busy = %t, want %t", got, want)
	}
}

func assertRuntimeCodeBuddyNotice(t *testing.T, tt *ui.Tester) {
	t.Helper()
	if !slices.ContainsFunc(tt.Texts(), func(text string) bool { return strings.Contains(text, "codebuddy-diagnostic-file") }) {
		t.Fatalf("independent CodeBuddy discovery diagnostic was not rendered: %v", tt.Texts())
	}
}

type runtimeSourceRead struct {
	rows  []report.SourceStatus
	reply chan error
}

type runtimeSourceReadControl struct {
	active   atomic.Bool
	calls    chan runtimeSourceRead
	canceled chan struct{}
}

func newRuntimeSourceReadControl() *runtimeSourceReadControl {
	return &runtimeSourceReadControl{calls: make(chan runtimeSourceRead, 2), canceled: make(chan struct{}, 1)}
}

func (c *runtimeSourceReadControl) attach(r *businessRuntime) {
	// Hold or fail only publication of the real status read. The production
	// runtime observer, service and coalescing resource controller are intact.
	r.business.Resources = controller.NewResources(controller.ResourcesDeps{
		Context: r.ctx,
		ReadSourceStatus: func(ctx context.Context) ([]report.SourceStatus, error) {
			rows, err := r.readSourceStatus(ctx)
			if err != nil || !c.active.Load() {
				return rows, err
			}
			call := runtimeSourceRead{rows: rows, reply: make(chan error, 1)}
			select {
			case c.calls <- call:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case err := <-call.reply:
				return rows, err
			case <-ctx.Done():
				c.canceled <- struct{}{}
				return nil, ctx.Err()
			}
		},
		ReadPricingStatus: func(context.Context) (pricing.PricingStatus, error) { return pricing.PricingStatus{}, nil },
		SyncModelsDev: func(context.Context) (modelsdev.SyncReport, error) {
			return modelsdev.SyncReport{}, errors.New("not a price-sync witness")
		},
		SyncOpenRouter: func(context.Context) (openrouter.SyncReport, error) {
			return openrouter.SyncReport{}, errors.New("not a price-sync witness")
		},
	})
}

func (c *runtimeSourceReadControl) next(t *testing.T) runtimeSourceRead {
	t.Helper()
	select {
	case call := <-c.calls:
		return call
	case <-time.After(4 * time.Second):
		t.Fatal("no runtime source-status read started")
		return runtimeSourceRead{}
	}
}

func (c *runtimeSourceReadControl) assertIdle(t *testing.T, r *businessRuntime) {
	t.Helper()
	if r.business.Resources.SourceSnapshot().Loading || len(c.calls) != 0 {
		t.Fatal("the runtime restarted status discovery without a new scoped diagnostic change")
	}
}
