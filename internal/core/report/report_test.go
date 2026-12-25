package report

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/source/antigravity"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestCollectorMovedClaudeCopyRemainsOneFact(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	first, replay := filepath.Join(root, "first"), filepath.Join(root, "replay")
	ctx := context.Background()
	writeClaude := func(path, session string, copyEvidence bool) {
		t.Helper()
		r := map[string]any{"type": "assistant", "sessionId": session, "timestamp": "2026-05-11T18:00:00Z",
			"message": map[string]any{"id": "same-msg", "model": "sample", "usage": map[string]int{"input_tokens": 10, "output_tokens": 2, "cache_creation_input_tokens": 3, "cache_read_input_tokens": 4}}}
		if copyEvidence {
			r["uuid"], r["requestId"] = "known-copy", "known-request"
		}
		body, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(body, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeClaude(filepath.Join(first, "project-a", "request.jsonl"), "s-a", true)
	writeClaude(filepath.Join(first, "project-b", "request.jsonl"), "s-b", true)
	writeClaude(filepath.Join(replay, "project-b", "moved.jsonl"), "s-b", false)
	service := NewService(ServiceConfig{Tracker: collectionstatus.New()})
	defer service.Close()
	for n, source := range []string{first, replay} {
		opts := SummaryOptions{DataDir: filepath.Join(root, "state"), By: aggregate.ByDay, SourcePlans: []SourcePlan{{Agent: model.ClaudeCode, Root: source}}}
		s, err := service.Summary(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		if s.Totals.Requests != 1 || s.Totals.Tokens.Total().String() != "19" || len(s.Sources) != 1 || s.Sources[0].Stats.Events != 1 {
			t.Fatalf("round %d summary=%+v", n, s)
		}
		page, err := service.QueryEvents(ctx, s.QueryID, query.EventFilter{})
		if err != nil || page.Total != 1 || len(page.Rows) != 1 {
			t.Fatalf("round %d page=%+v, err=%v", n, page, err)
		}
		if !service.Release(s.QueryID) {
			t.Fatal("summary query could not be released")
		}
	}
}

func TestDisabledAppsExcludedBeforeAggregationAndPaging(t *testing.T) {
	ctx, root := t.Context(), testutil.RecycledTempDir(t)
	service := NewService(ServiceConfig{Tracker: collectionstatus.New(), Queries: query.Config{PrecomputeGroups: true}})
	defer service.Close()
	db, err := service.openHistory(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	at := rollupTestInstant(t, "2026-05-11T00:30:00Z")
	claude := rollupTestEvent("claude", "sample", "sample", at, 12, 8)
	codex := rollupTestEvent("codex", "sample", "sample", at.Add(time.Hour), 6, 1)
	codex.App = model.Codex
	if _, err = db.WriteCollected(ctx, []history.EventWrite{claude, codex}, nil); err != nil {
		t.Fatal(err)
	}
	row := rollupTestRow("ccs", "daily", "UTC", 2, 29, 1, nil, false).DailyRollupWrite
	row.InputSemantics = 2
	run := history.ImportRunRecord{LogicalSource: "ccs", SourcePath: filepath.Join(root, "fixture.db"), SourceSchema: "daily",
		StartedUTC: "2026-05-12T00:00:00Z", Status: "committed", ImportRevision: history.ImportRunRevisionDecimalCost}
	if _, err = db.ApplyRollupImport(ctx, []history.DailyRollupWrite{row}, history.KeepExisting, run, nil); err != nil {
		t.Fatal(err)
	}
	zone, day := "UTC", "2026-05-11"
	opts := SummaryOptions{DataDir: root, AsOf: at.AddDate(0, 0, 2), Timezone: &zone, SourcePlans: []SourcePlan{}, Rollups: RollupsAuto}
	var previous string
	check := func(by aggregate.GroupBy, requests uint64, tokens string, wantRows int) {
		t.Helper()
		opts.By = by
		h, err := service.QueryBegin(ctx, opts, previous == "")
		if err != nil {
			t.Fatal(err)
		}
		if previous != "" {
			service.Release(previous)
		}
		previous = h.QueryID
		s, err := service.QuerySummary(ctx, h.QueryID)
		if err != nil || s.Totals.Requests != requests || s.Totals.Tokens.Total().String() != tokens {
			t.Fatalf("%s: requests=%d tokens=%s, want %d/%s, err=%v", by, s.Totals.Requests, s.Totals.Tokens.Total().String(), requests, tokens, err)
		}
		<-service.WarmGroups(ctx, h.QueryID)
		limit := 1
		f := query.EventFilter{Limit: &limit}
		for i := 0; ; i++ {
			page, err := service.QueryEvents(ctx, h.QueryID, f)
			if err != nil || page.Total != uint64(wantRows) || len(page.Rows) != min(1, wantRows-i) {
				t.Fatalf("%s page %d: %+v %v", by, i, page, err)
			}
			if wantRows == 0 {
				break
			}
			r := page.Rows[0]
			if opts.DisabledApps.Contains(r.Agent) {
				t.Fatalf("disabled app on page %d: %s", i, r.Agent)
			}
			if i+1 == wantRows {
				break
			}
			f.Before = &r.Cursor
		}
	}
	check(aggregate.ByModel, 4, "57", 3)
	opts.DisabledApps.Set(model.ClaudeCode, true)
	for _, by := range []aggregate.GroupBy{aggregate.ByModel, aggregate.ByDay, aggregate.ByAgent, aggregate.ByProject} {
		check(by, 1, "7", 1)
	}
	opts.Range = timeutil.QueryRangeOptions{From: &day, To: &day}
	check(aggregate.ByModel, 1, "7", 1)
	opts.Range = timeutil.QueryRangeOptions{}
	for _, app := range model.AgentKinds() {
		opts.DisabledApps.Set(app, true)
	}
	check(aggregate.ByAgent, 0, "0", 0)
	opts.DisabledApps.Set(model.ClaudeCode, false)
	check(aggregate.ByDay, 3, "50", 2)
	opts.DisabledApps.Set(model.Codex, false)
	check(aggregate.ByModel, 4, "57", 3)
	for _, id := range []model.AgentKind{model.ClaudeCode, model.Codex} {
		if n, err := db.EventCountOf(ctx, id); err != nil || n != 1 {
			t.Fatalf("%s stored count=%d %v", id, n, err)
		}
	}
}

func TestPrecomputeDoesNotMixDayAndForeignRollups(t *testing.T) {
	ctx, root := t.Context(), testutil.RecycledTempDir(t)
	service := NewService(ServiceConfig{Tracker: collectionstatus.New(), Queries: query.Config{PrecomputeGroups: true}})
	defer service.Close()
	db, err := service.openHistory(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	at := rollupTestInstant(t, "2026-05-11T00:30:00Z")
	if _, err = db.WriteCollected(ctx, []history.EventWrite{rollupTestEvent("only", "sample", "sample", at, 1, 1)}, nil); err != nil {
		t.Fatal(err)
	}
	row := rollupTestRow("test", "sample", "Asia/Shanghai", 4, 20, 20, nil, false).DailyRollupWrite
	row.LogicalSource = "ccs"
	row.InputSemantics = 2
	run := history.ImportRunRecord{LogicalSource: "ccs", SourcePath: filepath.Join(root, "fixture.db"), SourceSchema: "daily",
		StartedUTC: "2026-05-12T00:00:00Z", Status: "committed", ImportRevision: history.ImportRunRevisionDecimalCost}
	if _, err = db.ApplyRollupImport(ctx, []history.DailyRollupWrite{row}, history.KeepExisting, run, nil); err != nil {
		t.Fatal(err)
	}
	zone := "UTC"
	opts := SummaryOptions{DataDir: root, AsOf: at.AddDate(0, 0, 2), Timezone: &zone, SourcePlans: []SourcePlan{}}
	var prev string
	for _, step := range []struct {
		by       aggregate.GroupBy
		mode     RollupsMode
		requests uint64
		mismatch bool
	}{
		{aggregate.ByModel, RollupsAuto, 4, false},
		{aggregate.ByDay, RollupsAuto, 1, true},
		{aggregate.ByProject, RollupsAuto, 4, false},
		{aggregate.ByAgent, DetailOnly, 1, false},
		{aggregate.ByAgent, RollupsAuto, 4, false},
	} {
		opts.By, opts.Rollups = step.by, step.mode
		h, err := service.QueryBegin(ctx, opts, prev == "")
		if err != nil {
			t.Fatal(err)
		}
		if prev != "" {
			service.Release(prev)
		}
		prev = h.QueryID
		got, err := service.QuerySummary(ctx, h.QueryID)
		if err != nil || got.Totals.Requests != step.requests || (got.RollupCoverage.TimezoneMismatch != nil) != step.mismatch {
			t.Fatalf("%s %s: requests=%d coverage=%+v err=%v", step.by, step.mode, got.Totals.Requests, got.RollupCoverage, err)
		}
		<-service.WarmGroups(ctx, h.QueryID)
	}
}

func TestWindowsChinaLocalAndExplicitShanghaiYieldEqualCCSRollups(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "history.db")
	h, err := history.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	amount, err := decimal.ParseInput("0.1234567890123456789")
	if err != nil {
		t.Fatal(err)
	}
	row := history.DailyRollupWrite{LogicalSource: "ccs", Day: "2026-05-11", SourceTZ: "Asia/Shanghai", App: model.ClaudeCode,
		ProviderID: "synthetic", Model: "test-model", RequestCount: 2, Tokens: model.TokenCounts{Input: 10, Output: 20, CacheWrite: 30, CacheRead: 40},
		InputSemantics: 2, SourceCostUSD: &amount}
	run := history.ImportRunRecord{LogicalSource: "ccs", SourcePath: filepath.Join(root, "synthetic-ccs.db"), SourceSchema: "ccs-user-version-24",
		StartedUTC: "2026-05-13T00:00:00Z", Status: "committed", ImportRevision: history.ImportRunRevisionDecimalCost}
	if _, err := h.ApplyRollupImport(ctx, []history.DailyRollupWrite{row}, history.KeepExisting, run, nil); err != nil {
		_ = h.Close()
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	local, explicit, day := "local", "Asia/Shanghai", "2026-05-11"
	for _, region := range []string{"CN", "HK"} {
		t.Run(region, func(t *testing.T) {
			service := NewService(ServiceConfig{Tracker: collectionstatus.New()})
			defer service.Close()
			service.resolve = func(name *string) (*time.Location, string, error) {
				if name != nil && *name == local {
					// Same production mapped key in both territory fixtures.
					return timeutil.ResolveWindowsKey("China Standard Time")
				}
				return timeutil.ResolveTZ(name)
			}
			opts := SummaryOptions{DataDir: root, HistoryPath: path, By: aggregate.ByDay, Range: timeutil.QueryRangeOptions{From: &day, To: &day},
				AsOf: time.Date(2026, 5, 15, 0, 0, 0, 0, time.UTC), Timezone: &local}
			a, err := service.Summary(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			opts.Timezone = &explicit
			b, err := service.Summary(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			if a.Timezone != explicit || b.Timezone != explicit || a.RollupCoverage.TimezoneMismatch != nil || b.RollupCoverage.TimezoneMismatch != nil {
				t.Fatalf("zones or coverage differ for %s: %s/%s, %v/%v", region, a.Timezone, b.Timezone, a.RollupCoverage, b.RollupCoverage)
			}
			if a.Totals.Requests != 2 || a.Totals.Tokens.Total().String() != "100" || a.Totals.TotalCostUSD == nil || a.Totals.TotalCostUSD.Cmp(amount) != 0 ||
				!reflect.DeepEqual(a.Totals, b.Totals) || !reflect.DeepEqual(a.Groups, b.Groups) || !reflect.DeepEqual(a.RollupCoverage, b.RollupCoverage) {
				t.Fatalf("local Shanghai versus explicit: %+v != %+v", a, b)
			}
		})
	}
}

func TestReportViewOnlyReuseFiltersSourcesAndRebuildsOnPriceChange(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	claudeRoot := filepath.Join(root, "claude")
	if err := os.MkdirAll(claudeRoot, 0700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","sessionId":"s","timestamp":"2026-05-11T18:00:00Z","message":{"id":"m","model":"synthetic","usage":{"input_tokens":1000000}}}` + "\n"
	if err := os.WriteFile(filepath.Join(claudeRoot, "request.jsonl"), []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	tracker := collectionstatus.New()
	service := NewService(ServiceConfig{Tracker: tracker})
	defer service.Close()
	data := filepath.Join(root, "state")
	opts := SummaryOptions{DataDir: data, SourcePlans: []SourcePlan{{Agent: model.ClaudeCode, Root: claudeRoot},
		{Agent: model.WorkBuddy, Root: filepath.Join(root, "explicit-workbuddy-missing")}}}
	full, err := service.Summary(ctx, opts)
	if err != nil || len(full.Sources) != 2 || len(full.Warnings) != 1 || !strings.Contains(full.Warnings[0], "explicit-workbuddy-missing") {
		t.Fatalf("all source result=%+v, %v", full, err)
	}
	baselineRun := tracker.Snapshot().RunID
	claude := model.ClaudeCode
	opts.Agent = &claude
	handle, err := service.QueryBegin(ctx, opts, false)
	if err != nil {
		t.Fatal(err)
	}
	filtered, err := service.QuerySummary(ctx, handle.QueryID)
	if err != nil || len(filtered.Sources) != 1 || len(filtered.Warnings) != 0 || tracker.Snapshot().RunID != baselineRun {
		t.Fatalf("view-only query re-collected instead of filtering: %+v, %v", filtered, err)
	}
	if err := os.WriteFile(filepath.Join(data, "pricing.toml"), []byte("[[model]]\nprefix='synthetic'\ninput=0.1234567890123456789\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pricedHandle, err := service.QueryBegin(ctx, opts, false)
	if err != nil {
		t.Fatal(err)
	}
	priced, err := service.QuerySummary(ctx, pricedHandle.QueryID)
	if err != nil || priced.PricingRevision == filtered.PricingRevision || priced.Totals.CostUSD.String() != "0.1234567890123456789" || tracker.Snapshot().RunID != baselineRun+1 {
		t.Fatalf("changed prices not reloaded exactly: %+v, %v", priced, err)
	}
	old, err := service.QuerySummary(ctx, handle.QueryID)
	if err != nil || old.PricingRevision != filtered.PricingRevision || !old.Totals.CostUSD.IsZero() {
		t.Fatalf("published session mutated with prices: %+v, %v", old, err)
	}
}

func TestReportConcurrentCollectionFollowsOneLeader(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	tracker := collectionstatus.New()
	service := NewService(ServiceConfig{Tracker: tracker})
	defer service.Close()
	opts := SummaryOptions{DataDir: root}
	started, release := make(chan struct{}), make(chan struct{})
	var finish sync.Once
	defer finish.Do(func() { close(release) })
	unregister := tracker.RegisterObserver(func(v collectionstatus.Status) {
		if v.Phase == collectionstatus.Running && v.RunID == 1 {
			close(started)
			<-release
		}
	})
	defer unregister()
	done := make(chan error, 2)
	for j := 0; j < 2; j++ {
		go func() { _, _, err := service.CollectOnly(ctx, opts); done <- err }()
		if j == 0 {
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("leader did not start")
			}
		}
	}
	for {
		service.flightMu.Lock()
		waiter := false
		for _, f := range service.flights {
			waiter = waiter || f.waiters == 1
		}
		service.flightMu.Unlock()
		if waiter {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("second collector did not join the in-flight round")
		}
		runtime.Gosched()
	}
	finish.Do(func() { close(release) })
	for j := 0; j < 2; j++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if status := tracker.Snapshot(); status.RunID != 1 || status.Phase != collectionstatus.Succeeded {
		t.Fatalf("tracked more than one actual collection: %+v", status)
	}
}

func TestReportHistoryOpenFailureUpdatesStatusAndKeepsLastGeneration(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	tracker := collectionstatus.New()
	service := NewService(ServiceConfig{Tracker: tracker})
	defer service.Close()
	good := SummaryOptions{DataDir: filepath.Join(root, "good")}
	info, err := service.CacheStats(ctx, good)
	if err != nil || info.Files != 0 || info.Events != 0 {
		t.Fatalf("empty cache stats=%+v, %v", info, err)
	}
	if _, err := os.Lstat(info.Path); !os.IsNotExist(err) {
		t.Fatalf("reading absent cache was mutating: %v", err)
	}
	gen, _, err := service.CollectOnly(ctx, good)
	if err != nil {
		t.Fatal(err)
	}
	bad := SummaryOptions{DataDir: root, HistoryPath: filepath.Join(root, "broken.db")}
	if err := os.WriteFile(bad.HistoryPath, []byte("not SQLite"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.CollectOnly(ctx, bad); err == nil {
		t.Fatal("invalid history opened")
	}
	state := tracker.Snapshot()
	if state.Phase != collectionstatus.Failed || state.Error == nil || state.LatestGeneration == nil || *state.LatestGeneration != gen {
		t.Fatalf("failed status didn't retain generation: %+v", state)
	}
	if _, _, err := service.CollectOnly(ctx, good); err != nil || tracker.Snapshot().Phase != collectionstatus.Succeeded {
		t.Fatalf("healthy round did not recover: %v", err)
	}
}

func TestReportAntigravityFrozenProjectionDoesNotChangeIdentityOrSource(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	profile := filepath.Join(root, "ag")
	transcript := filepath.Join(profile, "brain", "sess", ".system_generated", "logs", "transcript.jsonl")
	nativeDb := filepath.Join(profile, "conversations", "sess.db")
	for _, path := range []string{transcript, nativeDb} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	body := `{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":1,"created_at":"2026-11-28T00:00:00Z","input_tokens":3}` + "\n" +
		`{"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","step_index":2,"created_at":"2026-11-28T00:01:00Z","output_tokens":1}` + "\n"
	if err := os.WriteFile(transcript, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	initial, err := antigravity.NewAdapter(profile, root, nil).ParseFile(transcript)
	if err != nil || len(initial.Events) != 2 {
		t.Fatalf("transcript fixture: %+v, %v", initial, err)
	}
	db, err := sqliteengine.OpenReadWrite(nativeDb, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"CREATE TABLE steps(idx INTEGER,step_type INTEGER,metadata BLOB)",
		"CREATE TABLE gen_metadata(idx INTEGER,data BLOB)",
		"INSERT INTO steps VALUES(1,15,X'A201021801'),(2,15,X'A201021801')",
		"INSERT INTO gen_metadata VALUES(1,X'0A109A010D666978747572652D6D6F64656C')",
	} {
		if _, err := db.ExecContext(ctx, sql); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(nativeDb)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(ServiceConfig{Tracker: collectionstatus.New()})
	defer service.Close()
	opts := SummaryOptions{DataDir: root, AcceptanceRoot: root, SourcePlans: []SourcePlan{{Agent: model.AntigravityCLI, Root: profile}}, By: aggregate.ByModel}
	got, err := service.Summary(ctx, opts)
	if err != nil || got.Totals.Requests != 2 || got.Totals.Tokens.Total().String() != "4" {
		t.Fatalf("report=%+v, %v", got, err)
	}
	page, err := service.QueryEvents(ctx, got.QueryID, query.EventFilter{})
	if err != nil || page.Total != 2 || len(page.Rows) != 2 || page.Rows[0].Model != model.UnknownModel || page.Rows[1].Model != "fixture-model" {
		t.Fatalf("projection applied outside exact planner row: %+v, %v", page, err)
	}
	owned, err := service.openHistory(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	read, err := owned.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if err := read.ForEachRowBatchWindow(ctx, history.RowWindow{}, 8, func(rows []history.Row) error {
		for _, row := range rows {
			if row.RecordID != nil && *row.RecordID == "1" && row.EventKey != initial.Events[0].NativeSourceKey() {
				t.Fatalf("native projection altered source identity: %q", row.EventKey)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(nativeDb); err != nil || !bytes.Equal(data, before) {
		t.Fatalf("projection modified native database: %v", err)
	}
	if _, err := os.Lstat(nativeDb + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("native projection created SHM: %v", err)
	}
}
