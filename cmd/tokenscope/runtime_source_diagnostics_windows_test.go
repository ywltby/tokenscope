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
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
	"github.com/ywltby/tokenscope/internal/ui/views"
)

func writeRuntimeCodeBuddy(t *testing.T, projects string, hasRequest bool) {
	t.Helper()
	root := filepath.Join(projects, "p")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"message","role":"user"}`
	if hasRequest {
		line = `{"type":"message","role":"assistant","sessionId":"s","id":"new","timestamp":1796169600001,"providerData":{"model":"fixture","usage":{"inputTokens":7,"outputTokens":3}}}`
	}
	if err := os.WriteFile(filepath.Join(root, "main.jsonl"), []byte(line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func runtimeHistoryCounts(tt *ui.Tester, files, events string) bool {
	tt.Frame()
	return strings.Contains(strings.Join(tt.Texts(), "|"), "Collected files|"+files+"|Saved requests|"+events+"|")
}

func TestSettingsUsageRefreshCollectsBeforeReadingCounters(t *testing.T) {
	// The fixture has no timer loop. This click must collect on its own.
	r, tt, _, _ := newRuntimeSourceWitness(t)
	awaitRuntimeSourceIdle(t, r)
	r.aux.LoadCache()
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Usage data")
	awaitRuntimeSourceCondition(t, "initial history counts", func() bool { return runtimeHistoryCounts(tt, "1", "6") })
	writeRuntimeCodeBuddy(t, filepath.Join(r.paths.cfg.Root, "sources", "codebuddy-cli", "projects"), true)
	before := r.business.Collection().RunID
	clickRuntimeSourceWitness(t, tt, "Refresh")
	if d := r.business.Dashboard.Snapshot(); d.RefreshPending && r.business.Collection().RunID == before {
		t.Fatalf("refresh only queued a hidden dashboard query: run %d -> %d, pending=%t, settings=%v",
			before, r.business.Collection().RunID, d.RefreshPending, tt.Texts())
	}
	awaitRuntimeSourceCondition(t, "manual collection and updated counts while still in settings", func() bool {
		c := r.business.Collection()
		return c.RunID > before && c.Phase == collectionstatus.Succeeded && c.Trigger != nil && *c.Trigger == report.Manual &&
			runtimeHistoryCounts(tt, "2", "7")
	})
	stats, err := r.service.CacheStats(r.ctx, r.base)
	if err != nil || stats.Files != 2 || stats.Events != 7 || r.importDB != nil {
		t.Fatalf("settings counts, DB or unsolicited import: %+v, %v, importer=%v", stats, err, r.importDB)
	}
	round := r.business.Collection().RunID
	clickRuntimeSourceWitness(t, tt, "Summary")
	awaitRuntimeSourceCondition(t, "summary after settings refresh", func() bool {
		d := r.business.Dashboard.Snapshot()
		return !d.Busy && !d.RefreshPending && d.Summary.Totals.Requests == 7
	})
	clickRuntimeSourceWitness(t, tt, "Settings")
	// Resuming a query may independently recheck a live ZCode ledger.
	last := r.business.Collection()
	if !runtimeHistoryCounts(tt, "2", "7") || last.RunID > round+1 ||
		last.RunID > round && (last.Trigger == nil || *last.Trigger != report.Auto || last.Changed) {
		t.Fatalf("returning to settings repeated the manual action or changed totals: %d -> %+v, %v", round, last, tt.Texts())
	}
}

func TestSettingsUsageRefreshRespectsDisabledSourceAndLatestSettings(t *testing.T) {
	r, tt, _, _ := newRuntimeSourceWitness(t)
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Usage data")
	writeRuntimeCodeBuddy(t, filepath.Join(r.paths.cfg.Root, "sources", "codebuddy-cli", "projects"), true)
	for _, enabled := range []bool{false, true} {
		if err := r.saveSettings(func(s *settings.Settings) error {
			cfg := settings.DefaultSourceConfig()
			cfg.Enabled = enabled
			s.Sources.CodeBuddyCLI = &cfg
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		prev := r.business.Collection().RunID
		clickRuntimeSourceWitness(t, tt, "Refresh")
		r.aux.WaitForCache()
		last := r.business.Collection()
		files, events := "1", "6"
		if enabled {
			files, events = "2", "7"
		}
		if last.RunID != prev+1 || last.Phase != collectionstatus.Succeeded || last.Trigger == nil || *last.Trigger != report.Manual || !runtimeHistoryCounts(tt, files, events) {
			t.Fatalf("source enabled=%t, round=%+v, counts=%v", enabled, last, tt.Texts())
		}
	}
}

func TestSettingsUsageTracksStartupAndScheduledCollection(t *testing.T) {
	r, tt, _, _ := newRuntimeSourceWitness(t)
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Usage data")
	awaitRuntimeSourceCondition(t, "initial history counts", func() bool { return runtimeHistoryCounts(tt, "1", "6") })
	writeRuntimeCodeBuddy(t, filepath.Join(r.paths.cfg.Root, "sources", "codebuddy-cli", "projects"), true)
	r.collectScheduled()
	awaitRuntimeSourceCondition(t, "scheduled history counts in settings", func() bool { return runtimeHistoryCounts(tt, "2", "7") })
	if r.importDB != nil {
		t.Fatal("showing usage opened the CCS importer")
	}
}

func TestSettingsUsageManualRefreshCoversClickDuringOlderCollection(t *testing.T) {
	r, tt, _, _ := newRuntimeSourceWitness(t, func(runtime *businessRuntime) {
		app := model.ZCode
		runtime.business.Initial.Options.Agent = &app
	})
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Usage data")
	awaitRuntimeSourceCondition(t, "filtered initial history", func() bool { return runtimeHistoryCounts(tt, "1", "6") })

	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var held atomic.Bool
	unregister := r.service.Tracker().RegisterObserver(func(s collectionstatus.Status) {
		if s.Phase == collectionstatus.Succeeded && held.CompareAndSwap(false, true) {
			close(started)
			select {
			case <-release:
			case <-r.ctx.Done():
			}
		}
	})
	defer unregister()
	go func() { defer close(done); r.collectScheduled() }()
	awaitRuntimeRead(t, started)
	older := r.business.Collection().RunID
	writeRuntimeCodeBuddy(t, filepath.Join(r.paths.cfg.Root, "sources", "codebuddy-cli", "projects"), true)
	clickRuntimeSourceWitness(t, tt, "Refresh")
	finish()
	awaitRuntimeRead(t, done)
	awaitRuntimeSourceCondition(t, "a new manual round after the in-flight scan", func() bool {
		last := r.business.Collection()
		return last.RunID > older && last.Phase == collectionstatus.Succeeded && last.Trigger != nil &&
			*last.Trigger == report.Manual && runtimeHistoryCounts(tt, "2", "7")
	})
	clickRuntimeSourceWitness(t, tt, "Summary")
	awaitRuntimeSourceCondition(t, "filtered query to resume", func() bool {
		d := r.business.Dashboard.Snapshot()
		return !d.Busy && !d.RefreshPending && d.Summary.Totals.Requests == 6
	})
}

func TestCodeBuddySourceRecoveryUpdatesBothRuntimePages(t *testing.T) {
	for _, hasRequest := range []bool{true, false} {
		name := "unchanged-usage"
		if hasRequest {
			name = "new-request"
		}
		t.Run(name, func(t *testing.T) {
			r, tt, _, _ := newRuntimeSourceWitness(t)
			root := filepath.Join(r.paths.cfg.Root, "sources", "cb-extra", "projects")
			if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(root, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := r.saveSettings(func(s *settings.Settings) error {
				cfg := settings.DefaultSourceConfig()
				cfg.AdditionalPaths = []settings.AdditionalSourcePath{{Path: root, Enabled: true}}
				s.Sources.CodeBuddyCLI = &cfg
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			r.collectScheduled()
			awaitRuntimeRead(t, r.business.Resources.ReadSourceStatus())
			// Freeze the original root error in the query, just like opening
			// the app while the configured path is still a regular file.
			awaitRuntimeRead(t, r.business.Dashboard.Refresh(controller.RefreshManual))
			checkNotice := func(want bool) {
				t.Helper()
				tt.Frame()
				if _, ok := tt.Find("Expand notices"); ok {
					clickRuntimeSourceWitness(t, tt, "Expand notices")
				}
				if got := strings.Contains(strings.Join(tt.Texts(), "|"), "CodeBuddy CLI data path is not a directory: "+root); got != want {
					t.Errorf("rendered CodeBuddy path warning=%t, want %t: %v", got, want, tt.Texts())
				}
				if !want {
					for _, line := range tt.Texts() {
						if strings.Contains(line, root) || strings.Contains(line, "CodeBuddy 会话根不可读") {
							t.Errorf("obsolete raw directory warning in active view: %q", line)
						}
					}
				}
			}
			checkNotice(true)
			if !hasRequest {
				awaitRuntimeRead(t, r.business.Dashboard.LoadMore())
			}
			before := r.business.Dashboard.Snapshot()
			if err := os.Rename(root, root+".bak"); err != nil {
				t.Fatal(err)
			}
			writeRuntimeCodeBuddy(t, root, hasRequest)
			r.collectScheduled()
			round := r.business.Collection()
			if round.Phase != collectionstatus.Succeeded || round.Changed != hasRequest {
				t.Fatalf("recovery did not finish with expected generation change: %+v", round)
			}
			if hasRequest {
				awaitRuntimeSourceCondition(t, "seventh request", func() bool {
					d := r.business.Dashboard.Snapshot()
					return !d.Busy && d.Summary.Totals.Requests == 7
				})
			}
			awaitRuntimeSourceIdle(t, r)
			after := r.business.Dashboard.Snapshot()
			if !hasRequest && (after.Query.QueryID != before.Query.QueryID || after.Query.Generation != before.Query.Generation ||
				after.RefreshPending || after.RefreshHint || len(after.Events.Rows) != 4 || after.Events.Rows[3].Cursor != before.Events.Rows[3].Cursor) {
				t.Fatalf("diagnostic-only recovery altered the frozen page: %+v -> %+v", before.Query, after)
			}
			if rows := r.business.Resources.SourceSnapshot().Rows; !slices.ContainsFunc(rows, func(row report.SourceStatus) bool {
				return row.Agent == model.CodeBuddyCLI && row.State == "ready" && row.Files == 1 && len(row.Diagnostics) == 0
			}) {
				t.Errorf("requests=%d warnings=%v, shared status did not recover: %+v", after.Summary.Totals.Requests, after.Summary.Warnings, rows)
			}
			checkNotice(false)
			clickRuntimeSourceWitness(t, tt, "Settings")
			clickRuntimeSourceWitness(t, tt, "Data sources")
			checkNotice(false)
			if !hasRequest {
				clickRuntimeSourceWitness(t, tt, "Summary")
				awaitRuntimeRead(t, r.business.Dashboard.LoadMore())
				if d := r.business.Dashboard.Snapshot(); len(d.Events.Rows) != 6 || d.Events.QueryID != before.Query.QueryID {
					t.Fatalf("could not continue old page: %+v", d.Events)
				}
			}
		})
	}
}

func TestCodeBuddyDiscoveryReadDuringRecoveryIsSuperseded(t *testing.T) {
	control := newRuntimeSourceReadControl()
	r, _, _, _ := newRuntimeSourceWitness(t, control.attach)
	project := filepath.Join(r.paths.cfg.Root, "sources", "codebuddy-cli", "projects")
	if err := os.MkdirAll(filepath.Dir(project), 0700); err != nil {
		t.Fatal(err)
	}
	writeRuntimeCodeBuddy(t, project, false)
	r.collectScheduled()
	awaitRuntimeRead(t, r.business.Resources.ReadSourceStatus())
	before := r.business.Dashboard.Snapshot()
	backup := project + ".old"
	if err := os.Rename(project, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project, nil, 0600); err != nil {
		t.Fatal(err)
	}
	control.active.Store(true)
	done := r.business.Resources.ReadSourceStatus()
	old := control.next(t)
	if !slices.ContainsFunc(old.rows, func(s report.SourceStatus) bool {
		return s.Agent == model.CodeBuddyCLI && s.State == "inaccessible"
	}) {
		t.Fatalf("old independent read missed the temporary fault: %+v", old.rows)
	}
	if err := os.Rename(project, project+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, project); err != nil {
		t.Fatal(err)
	}
	r.collectScheduled()
	old.reply <- errors.New("stale observation")
	fresh := control.next(t)
	if s := r.business.Resources.SourceSnapshot(); !s.Loading || s.ReadError != nil {
		t.Fatalf("old observation published: %+v", s)
	}
	fresh.reply <- nil
	awaitRuntimeRead(t, done)
	if s := r.business.Resources.SourceSnapshot(); s.ReadError != nil || !slices.ContainsFunc(s.Rows, func(row report.SourceStatus) bool {
		return row.Agent == model.CodeBuddyCLI && row.Files == 1 && len(row.Diagnostics) == 0
	}) {
		t.Fatalf("no fresh discovery: %+v", s)
	}
	r.collectScheduled()
	control.assertIdle(t, r)
	if d := r.business.Dashboard.Snapshot(); d.Query.QueryID != before.Query.QueryID || d.Query.Generation != before.Query.Generation {
		t.Fatalf("discovery replaced query: old=%+v new=%+v", before.Query, d.Query)
	}
}

func TestZCodeConfiguredMissingLedgerRecoveryRefreshesBothRuntimePages(t *testing.T) {
	control := newRuntimeSourceReadControl()
	r, tt, _, _ := newRuntimeSourceWitness(t, control.attach)
	secondRoot := filepath.Join(r.paths.cfg.Root, "sources", "zcode-second")
	secondPath := filepath.Join(secondRoot, "cli", "db", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(secondPath), 0700); err != nil {
		t.Fatal(err)
	}
	wrongType := filepath.Join(r.paths.cfg.Root, "codebuddy-diagnostic-file")
	if err := os.WriteFile(wrongType, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.saveSettings(func(s *settings.Settings) error {
		zcode, codebuddy := settings.DefaultSourceConfig(), settings.DefaultSourceConfig()
		zcode.AdditionalPaths = []settings.AdditionalSourcePath{{Path: secondRoot, Enabled: true}}
		codebuddy.AdditionalPaths = []settings.AdditionalSourcePath{{Path: wrongType, Enabled: true}}
		s.Sources.ZCode, s.Sources.CodeBuddyCLI = &zcode, &codebuddy
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.collectScheduled()
	awaitRuntimeRead(t, r.business.Resources.ReadSourceStatus())
	old := runtimeZCodeStatus(r)
	missing := func(row report.SourceStatus) bool {
		return slices.ContainsFunc(row.Diagnostics, func(f report.SourceFault) bool {
			return f.Kind == report.FaultMissing && f.Path == secondPath
		})
	}
	if old.Files != 1 || !missing(old) || hasRuntimeBusyFault(old) {
		t.Fatalf("fixture did not show one ledger and one missing configured ledger: %+v", old)
	}
	assertRuntimeMissingLedgerNotice(t, tt, secondPath, true)
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Data sources")
	assertRuntimeMissingLedgerNotice(t, tt, secondPath, true)
	clickRuntimeSourceWitness(t, tt, "Summary")
	seedRuntimeZCode(t, secondPath, "second-request", 1)
	r.collectScheduled()
	awaitRuntimeSourceCondition(t, "seven requests from background collection", func() bool {
		d := r.business.Dashboard.Snapshot()
		return !d.Busy && d.Summary.Totals.Requests == 7
	})
	awaitRuntimeSourceCondition(t, "same-scope discovery refresh of the returned ZCode ledger", func() bool {
		row := runtimeZCodeStatus(r)
		return !r.business.Resources.SourceSnapshot().Loading && row.Files == 2 && !missing(row)
	})
	if row := runtimeZCodeStatus(r); row.ZCodeRuntimeRevision != old.ZCodeRuntimeRevision || hasRuntimeBusyFault(row) {
		t.Fatalf("a discovery-only transition polluted the runtime diagnostic channel: old=%+v now=%+v", old, row)
	}
	assertRuntimeMissingLedgerNotice(t, tt, secondPath, false)
	clickRuntimeSourceWitness(t, tt, "Settings")
	clickRuntimeSourceWitness(t, tt, "Data sources")
	assertRuntimeMissingLedgerNotice(t, tt, secondPath, false)
	awaitRuntimeSourceIdle(t, r)
	control.active.Store(true)
	r.collectScheduled()
	if got := r.business.Collection(); got.Changed || got.SourceDiagnosticsChange != nil {
		t.Fatalf("an unchanged discovery observation emitted another status read: %+v", got)
	}
	control.assertIdle(t, r)
}

func TestZCodeTransientMissingStatusIsReconciledWithoutUsageChange(t *testing.T) {
	control := newRuntimeSourceReadControl()
	r, _, _, _ := newRuntimeSourceWitness(t, control.attach)
	secondRoot := filepath.Join(r.paths.cfg.Root, "sources", "zcode-second")
	secondPath := filepath.Join(secondRoot, "cli", "db", "db.sqlite")
	seedRuntimeZCode(t, secondPath, "second-request", 1)
	if err := r.saveSettings(func(s *settings.Settings) error {
		cfg := settings.DefaultSourceConfig()
		cfg.AdditionalPaths = []settings.AdditionalSourcePath{{Path: secondRoot, Enabled: true}}
		s.Sources.ZCode = &cfg
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.collectScheduled()
	awaitRuntimeRead(t, r.business.Resources.ReadSourceStatus())
	awaitRuntimeSourceCondition(t, "initial seven requests", func() bool {
		state := r.business.Dashboard.Snapshot()
		return !state.Busy && state.Summary.Totals.Requests == 7
	})
	initial := r.business.Dashboard.Snapshot()
	old := runtimeZCodeStatus(r)
	if old.Files != 2 || len(old.Diagnostics) != 0 {
		t.Fatalf("fixture did not start with two ready ledgers: %+v", old)
	}
	lastRun := r.business.Collection().RunID
	staged := secondPath + ".outside-discovery"
	if err := os.Rename(secondPath, staged); err != nil {
		t.Fatal(err)
	}
	// Only the independent status read sees the temporary disappearance.
	awaitRuntimeRead(t, r.business.Resources.ReadSourceStatus())
	if got := runtimeZCodeStatus(r); got.Files != 1 || !slices.ContainsFunc(got.Diagnostics, func(f report.SourceFault) bool {
		return f.Kind == report.FaultMissing && f.Path == secondPath
	}) {
		t.Fatalf("status-only read did not observe the missing ledger: %+v", got)
	}
	if err := os.Rename(staged, secondPath); err != nil {
		t.Fatal(err)
	}
	if r.business.Collection().RunID != lastRun {
		t.Fatal("the temporarily missing ledger must be observed only by status discovery, never by collection")
	}
	r.collectScheduled()
	round := r.business.Collection()
	if round.Phase != collectionstatus.Succeeded || round.Changed || round.LatestGeneration == nil || *round.LatestGeneration != initial.Query.Generation {
		t.Fatalf("the restored ledger should be unchanged from the preceding collection: %+v", round)
	}
	awaitRuntimeSourceCondition(t, "resource-only missing notice to clear after an unchanged collection", func() bool {
		row := runtimeZCodeStatus(r)
		return row.Files == 2 && len(row.Diagnostics) == 0 && !r.business.Resources.SourceSnapshot().Loading
	})
	if row, d := runtimeZCodeStatus(r), r.business.Dashboard.Snapshot(); row.ZCodeRuntimeRevision != old.ZCodeRuntimeRevision ||
		d.Query.QueryID != initial.Query.QueryID || d.Summary.Totals.Requests != 7 {
		t.Fatalf("reconciling a status-only discovery changed the frozen runtime result: row=%+v query=%+v", row, d.Query)
	}
	control.active.Store(true)
	r.collectScheduled()
	control.assertIdle(t, r)
}

func TestRuntimeSourceWitnessAwaitsQueuedManualRefresh(t *testing.T) {
	r, _, _, _ := newRuntimeSourceFixture(t)
	type queryAttempt struct {
		timezone string
		collect  bool
	}
	attempts := make(chan queryAttempt, 2)
	release := make(chan struct{})
	var entered atomic.Bool
	backend := &runtimeSourceTestBackend{
		businessRuntime: r,
		begin: func(ctx context.Context, opts report.SummaryOptions, collect bool) (query.QueryHandle, error) {
			attempts <- queryAttempt{timezone: *opts.Timezone, collect: collect}
			if !entered.Swap(true) {
				select {
				case <-release:
				case <-ctx.Done():
					return query.QueryHandle{}, ctx.Err()
				}
			}
			return r.QueryBegin(ctx, opts, collect)
		},
	}
	spec := r.business.Initial
	timezone := "Asia/Tokyo"
	spec.Options.Timezone = &timezone
	r.business.Dashboard.Close()
	r.business.Dashboard = controller.New(controller.Deps{Context: r.ctx, Query: backend, Initial: spec})
	first := r.business.Dashboard.SetQuery(spec)
	awaitAttempt := func(want queryAttempt) {
		t.Helper()
		select {
		case got := <-attempts:
			if got != want {
				t.Fatalf("query launch = %+v, want %+v", got, want)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("query was never launched: %+v", want)
		}
	}
	awaitAttempt(queryAttempt{timezone: timezone})
	previousRun := r.business.Collection().RunID
	queued := r.business.Dashboard.Refresh(controller.RefreshManual)
	if state := r.business.Dashboard.Snapshot(); queued != nil || !state.Busy || !state.RefreshPending {
		t.Fatalf("held first query did not queue the manual refresh: done=%v busy=%t pending=%t", queued, state.Busy, state.RefreshPending)
	}
	close(release)
	awaitRuntimeManualRefresh(t, r, queued, previousRun)
	awaitAttempt(queryAttempt{timezone: timezone, collect: true})
	awaitRuntimeRead(t, first)
	if d := r.business.Dashboard.Snapshot(); d.Busy || d.RefreshPending || d.SummaryError != nil || d.EventsError != nil ||
		d.Summary.Totals.Requests != 6 || d.Summary.Timezone != timezone {
		t.Fatalf("queued manual refresh did not publish a result for the selected timezone: %+v", d)
	}
}

type runtimeSourceTestBackend struct {
	*businessRuntime
	begin func(context.Context, report.SummaryOptions, bool) (query.QueryHandle, error)
}

func (b *runtimeSourceTestBackend) QueryBegin(ctx context.Context, opts report.SummaryOptions, collect bool) (query.QueryHandle, error) {
	return b.begin(ctx, opts, collect)
}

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
	refreshRuntimeSourceWitness(t, r)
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
	refreshRuntimeSourceWitness(t, r)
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
	oldRuntimeRevision := runtimeZCodeStatus(r).ZCodeRuntimeRevision
	control.active.Store(true)
	busy := holdRuntimeSource(t, path)
	r.collectScheduled()
	occupied := r.business.Collection()
	if occupied.SourceDiagnosticsChange == nil || occupied.Changed {
		t.Fatalf("same-usage busy transition did not carry a diagnostic change: %+v", occupied)
	}
	control.next(t).reply <- nil
	awaitRuntimeSourceIdle(t, r)
	row := runtimeZCodeStatus(r)
	if !hasRuntimeBusyFault(row) || row.ZCodeRuntimeRevision <= oldRuntimeRevision {
		t.Fatalf("busy transition did not reach the runtime source state: %+v", row)
	}
	busy.revision = row.ZCodeRuntimeRevision
	r.observeCollectionStatus(occupied, nil)
	control.assertIdle(t, r)
	r.collectScheduled()
	if round := r.business.Collection(); round.SourceDiagnosticsChange != nil {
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
	if round := r.business.Collection(); round.SourceDiagnosticsChange != nil {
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
	if round := r.business.Collection(); round.SourceDiagnosticsChange == nil || round.SourceDiagnosticsChange.DataDir != opts.DataDir {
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
	r, gate, path, stop := newRuntimeSourceFixture(t, setup...)
	limit := 2
	r.business.Initial.Events.Limit = &limit
	awaitRuntimeRead(t, r.business.Dashboard.SetQuery(r.business.Initial))
	if got := r.business.Dashboard.Snapshot(); got.SummaryError != nil || got.EventsError != nil ||
		got.Summary.Totals.Requests != 6 || len(got.Events.Rows) != 2 {
		t.Fatalf("could not read initial runtime fixture: %+v", got)
	}
	view := views.NewRoot(views.RootOptions{Context: t.Context(), Gate: gate})
	// Match the view interaction fixtures. These checks inspect live
	// controls and counters. Glass pixels are checked in ui-system and
	// the dedicated surface tests.
	tt := ui.NewTesterWith(view.Render, 1280, 820, ui.TesterOptions{Preferences: ui.Preferences{
		ReduceMotion: true, ReduceTransparency: true,
	}})
	tt.SetLocale("en")
	// Rendering may enqueue the initial timezone. Do not race it when a
	// witness needs to exercise the next real collection or continuation.
	tt.Frame()
	awaitRuntimeSourceCondition(t, "initial dashboard preferences", func() bool {
		d := r.business.Dashboard.Snapshot()
		return !d.Busy && !d.RefreshPending && d.SummaryError == nil && d.EventsError == nil
	})
	return r, tt, path, stop
}

func newRuntimeSourceFixture(t *testing.T, setup ...func(*businessRuntime)) (*businessRuntime, *privacy.Gate[views.Business], string, func()) {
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
	seedRuntimeZCode(t, path, "request", 6)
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
	return r, gate, path, stop
}

func seedRuntimeZCode(t *testing.T, path, prefix string, rows int) {
	t.Helper()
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
	cache_creation_input_tokens INTEGER);`)
	if err == nil {
		_, err = db.ExecContext(t.Context(), `
WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n < ?)
INSERT INTO model_usage SELECT ? || '-' || n, 'synthetic', 'runtime-zcode-' || n,
	1796169600000 + n, 'completed', 40, 3, 0, 0 FROM nums;`, rows, prefix)
	}
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
}

type runtimeBusySource struct {
	writer   *os.File
	revision uint64
}

func busyRuntimeSource(t *testing.T, r *businessRuntime, tt *ui.Tester, path string) *runtimeBusySource {
	t.Helper()
	state := holdRuntimeSource(t, path)
	refreshRuntimeSourceWitness(t, r)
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

func refreshRuntimeSourceWitness(t *testing.T, r *businessRuntime) {
	t.Helper()
	previousRun := r.business.Collection().RunID
	awaitRuntimeManualRefresh(t, r, r.business.Dashboard.Refresh(controller.RefreshManual), previousRun)
}

func awaitRuntimeManualRefresh(t *testing.T, r *businessRuntime, done <-chan struct{}, previousRun uint64) {
	t.Helper()
	if done != nil {
		awaitRuntimeRead(t, done)
	} else {
		// A nil channel can mean the in-flight query owns the worker. Wait
		// for the requested run, not merely the first query to finish.
		awaitRuntimeSourceCondition(t, "queued manual refresh to run and settle", func() bool {
			state := r.business.Dashboard.Snapshot()
			return !state.Busy && !state.RefreshPending && r.business.Collection().RunID > previousRun
		})
	}
	round, state := r.business.Collection(), r.business.Dashboard.Snapshot()
	if round.RunID <= previousRun || round.Phase != collectionstatus.Succeeded || round.Trigger == nil || *round.Trigger != report.Manual ||
		state.Query.QueryID == "" || state.SummaryError != nil || state.EventsError != nil {
		t.Fatalf("manual refresh did not finish successfully: collection=%+v summaryError=%v eventsError=%v", round, state.SummaryError, state.EventsError)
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

func assertRuntimeMissingLedgerNotice(t *testing.T, tt *ui.Tester, path string, want bool) {
	t.Helper()
	tt.Frame()
	if _, ok := tt.Find("Expand notices"); ok {
		clickRuntimeSourceWitness(t, tt, "Expand notices")
	}
	if got := slices.ContainsFunc(tt.Texts(), func(text string) bool {
		return strings.Contains(text, "ZCode database not found: "+path)
	}); got != want {
		t.Fatalf("rendered missing configured ledger = %t, want %t: %v", got, want, tt.Texts())
	}
	assertRuntimeCodeBuddyNotice(t, tt)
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
