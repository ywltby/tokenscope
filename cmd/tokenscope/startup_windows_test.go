package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
)

func TestStartupPublishesHistoryBeforeCollection(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "new request"}[changed], func(t *testing.T) {
			r, _, _, _ := newRuntimeSourceFixture(t)
			seed := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New()})
			opts, err := r.options(r.base)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = seed.CollectOnly(r.ctx, opts)
			if closeErr := seed.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			if changed {
				writeRuntimeCodeBuddy(t, filepath.Join(r.paths.cfg.Root, "sources", "codebuddy-cli", "projects"), true)
			}
			started, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			block := sync.OnceFunc(func() {
				close(started)
				select {
				case <-release:
				case <-r.ctx.Done():
				}
			})
			stop := r.service.Tracker().RegisterObserver(func(s collectionstatus.Status) {
				if s.Phase == collectionstatus.Running {
					block()
				}
			})
			defer stop()
			r.start()
			awaitRuntimeRead(t, started)
			first := r.business.Dashboard.Snapshot()
			if first.Query.QueryID == "" || first.Summary.Totals.Requests != 6 || first.Events.Total != 6 {
				t.Fatalf("startup waited for collection: query=%q, requests=%d, events=%d", first.Query.QueryID, first.Summary.Totals.Requests, first.Events.Total)
			}
			resume()
			want := uint64(6)
			if changed {
				want++
			}
			awaitRuntimeSourceCondition(t, "source diagnostics and history reconciled", func() bool {
				d := r.business.Dashboard.Snapshot()
				return r.business.Collection().Phase == collectionstatus.Succeeded && !d.Busy && len(d.Summary.Sources) > 0 && d.Summary.Totals.Requests == want && d.Events.Total == want
			})
			if d := r.business.Dashboard.Snapshot(); (d.Query.QueryID != first.Query.QueryID) != changed {
				t.Fatalf("query changed unexpectedly: %s -> %s, changed=%t", first.Query.QueryID, d.Query.QueryID, changed)
			}
			if got := r.business.Collection().RunID; got != 1 {
				t.Fatalf("startup ran %d source scans", got)
			}
		})
	}
}

func TestStartupPreviewMatchesFrozenInputs(t *testing.T) {
	r, _, _, _ := newRuntimeSourceFixture(t)
	awaitRuntimeRead(t, r.business.Dashboard.Refresh(controller.RefreshManual))
	d := r.business.Dashboard.Snapshot()
	path := r.previewFile()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	spec := r.business.Initial
	var preview dashboardPreview
	if err := json.Unmarshal(raw, &preview); err != nil {
		t.Fatal(err)
	}
	sum, err := previewChecksum(spec.Options, d.Query, preview.Totals)
	if err != nil {
		t.Fatal(err)
	}
	agent := model.ZCode
	zone, date := "UTC", "2026-12-17"
	for _, change := range []func(*report.SummaryOptions, *query.QueryHandle){
		func(o *report.SummaryOptions, _ *query.QueryHandle) { o.Agent = &agent },
		func(o *report.SummaryOptions, _ *query.QueryHandle) {
			o.DisabledApps.Set(agent, !o.DisabledApps.Contains(agent))
		},
		func(o *report.SummaryOptions, _ *query.QueryHandle) { o.Timezone = &zone },
		func(o *report.SummaryOptions, _ *query.QueryHandle) { o.By = "model" },
		func(o *report.SummaryOptions, _ *query.QueryHandle) { o.Rollups = report.DetailOnly },
		func(_ *report.SummaryOptions, h *query.QueryHandle) { h.Generation++ },
		func(_ *report.SummaryOptions, h *query.QueryHandle) { h.PricingRevision += "changed" },
		func(_ *report.SummaryOptions, h *query.QueryHandle) {
			h.Range = &query.RangeView{Granularity: "day", From: &date}
		},
	} {
		o, h := spec.Options, d.Query
		change(&o, &h)
		got, err := previewChecksum(o, h, preview.Totals)
		if err != nil || got == sum {
			t.Fatalf("invalid preview match for %+v (%v)", h, err)
		}
	}
	for _, tc := range []struct {
		name  string
		file  []byte
		match bool
	}{
		{"match", raw, true},
		{"altered", bytes.ReplaceAll(raw, []byte(`"requests":6`), []byte(`"requests":9`)), false},
		{"broken", []byte("{"), false},
		{"oversize", append(raw, bytes.Repeat([]byte(" "), maxPreviewBytes)...), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, tc.file, 0600); err != nil {
				t.Fatal(err)
			}
			var seen controller.Dashboard
			backend := &runtimeSourceTestBackend{businessRuntime: r, begin: func(ctx context.Context, o report.SummaryOptions, collect bool) (query.QueryHandle, error) {
				h, err := r.QueryBegin(ctx, o, collect)
				seen = r.business.Dashboard.Snapshot()
				return h, err
			}}
			r.business.Dashboard.Close()
			r.business.Dashboard = controller.New(controller.Deps{Context: r.ctx, Initial: spec, Query: backend})
			awaitRuntimeRead(t, r.business.Dashboard.Refresh(controller.RefreshStartup))
			if (seen.Preview != nil) != tc.match || seen.Query.QueryID != "" || len(seen.Events.Rows) != 0 || seen.Preview != nil && seen.Preview.Requests != 6 {
				t.Fatalf("preview before summary=%+v, query=%q", seen.Preview, seen.Query.QueryID)
			}
			if result := r.business.Dashboard.Snapshot(); result.Preview != nil || result.Summary.Totals.Requests != 6 || result.Events.Total != 6 {
				t.Fatalf("preview affected live result: %+v", result)
			}
		})
	}
}

func TestStartupEmptyHistoryCollectsBeforeDisplaying(t *testing.T) {
	r, _, _, _ := newRuntimeSourceFixture(t)
	r.start()
	awaitRuntimeSourceCondition(t, "first complete startup", func() bool {
		d := r.business.Dashboard.Snapshot()
		if d.Query.QueryID != "" && d.Summary.Totals.Requests == 0 {
			t.Fatal("published empty query before first collection")
		}
		return !d.Busy && d.Summary.Totals.Requests == 6
	})
	if s := r.business.Collection(); s.RunID != 1 || s.Trigger == nil || *s.Trigger != report.Startup {
		t.Fatalf("unexpected first collection: %+v", s)
	}
}

func TestStartupSettingsFailureRetainsHistoryAndCanRetry(t *testing.T) {
	r, _, _, _ := newRuntimeSourceFixture(t)
	c := r.business.Dashboard
	awaitRuntimeRead(t, c.Refresh(controller.RefreshManual))
	awaitRuntimeRead(t, c.Refresh(controller.RefreshStartup))
	initial := c.Snapshot()
	settings, err := os.ReadFile(r.paths.settings)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(r.paths.settings, []byte("timezone = ["), 0600); err != nil {
		t.Fatal(err)
	}
	r.collectStartup(initial.Query.QueryID)
	if d := c.Snapshot(); d.SummaryError == nil || d.Query.QueryID != initial.Query.QueryID || d.Summary.Totals.Requests != 6 {
		t.Fatalf("failed preflight must keep history and offer retry: %v", d.SummaryError)
	}
	if err = os.WriteFile(r.paths.settings, settings, 0600); err != nil {
		t.Fatal(err)
	}
	awaitRuntimeRead(t, c.RetryEvents())
	if d := c.Snapshot(); d.SummaryError != nil || d.Summary.HistoryOnly || d.Summary.Totals.Requests != 6 {
		t.Fatalf("startup retry failed: %+v", d)
	}
}

func TestStartupPersistsOnlyDashboardTotals(t *testing.T) {
	r, _, _, _ := newRuntimeSourceFixture(t)
	awaitRuntimeRead(t, r.business.Dashboard.Refresh(controller.RefreshManual))
	d := r.business.Dashboard.Snapshot()
	if d.Summary.Totals.Requests != 6 {
		t.Fatal("fixture query failed")
	}
	raw, err := os.ReadFile(filepath.Join(r.paths.dir, "dashboard-preview.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"runtime-zcode-", d.Query.QueryID, "pricing.toml", "groups", "cursor", "history.db"} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Errorf("preview disclosed %s", forbidden)
		}
	}
	if !bytes.Contains(raw, []byte(`"requests":6`)) {
		t.Fatal("missing totals")
	}
}
