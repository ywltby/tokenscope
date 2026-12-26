package report

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/source/qoder"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestQoderTranscriptCountsAndModels(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	key := testQoderKey(37)
	ring, err := qoder.NewStaticKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	ctx := qoder.WithKeyRing(t.Context(), ring)
	opts := SummaryOptions{DataDir: filepath.Join(root, "data"), Settings: qoderSettings(true), By: aggregate.ByModel, RequireNewRound: true}
	var paths []string
	for _, app := range []model.AgentKind{model.Qoder, model.QoderCN} {
		projects := filepath.Join(root, app.String(), "projects")
		opts.SourcePlans = append(opts.SourcePlans, SourcePlan{Agent: app, Root: projects})
		writeQoderStateFixture(t, projects, "p", "s", key, "C:/repo", []string{"C:/repo"}, "", 1, "2026-12-25T08:00:00Z", 100, 5, 40, 10)
		paths = append(paths, filepath.Join(projects, "p", "s.jsonl"))
	}
	const transcript = `{"sessionId":"s","type":"assistant","message":{"model":"auto","id":"m1"},"requestTokenAnchor":{"requestId":"r1"}}
{"sessionId":"s","type":"assistant","message":{"model":"auto","id":"m1","usage":{"request_id":"r1","input_tokens":0}}}
{"sessionId":"s","type":"assistant","message":{"model":"auto","id":"m2"},"requestTokenAnchor":{"requestId":"r2"}}
{"sessionId":"s","type":"assistant","isApiErrorMessage":true,"message":{"model":"irrelevant","id":"m3"}}
{"sessionId":"s","type":"assistant","isSidechain":true,"message":{"model":"irrelevant","id":"m4"}}
{"sessionId":"other","type":"assistant","message":{"model":"irrelevant","id":"m5"}}
{"sessionId":"s","type":"system","subtype":"compact_boundary","compactUsage":{"input_tokens":800}}
`
	for _, path := range paths {
		if err := os.WriteFile(path, []byte(transcript), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want uint64) {
		t.Helper()
		svc := NewService(ServiceConfig{})
		defer svc.Close()
		rep, err := svc.Summary(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Release(rep.QueryID)
		if rep.Totals.Requests != want || rep.Totals.Tokens.Total().String() != "230" || len(rep.DataGroups()) != 1 || len(rep.QoderDiagnostics)+len(rep.QoderCNDiagnostics) != 0 {
			t.Fatalf("want %d requests and 230 tokens, got %+v", want, rep.Totals)
		}
		g := rep.DataGroups()[0]
		if g.Label == nil || *g.Label != "auto" || g.Key == modelid.MissingKey || g.Requests != want || !g.UnknownPricing {
			t.Fatalf("unexpected group %+v", g)
		}
		page, err := svc.QueryEvents(ctx, rep.QueryID, query.EventFilter{Model: &g.Key})
		if err != nil || page.Total != want || uint64(len(page.Rows)) != want {
			t.Fatalf("detail=%+v err=%v", page, err)
		}
		var count int64
		for _, r := range page.Rows {
			count += r.ObservedRequests
			if r.ObservedRequests != 1 || r.Model != "auto" || r.CostUSD != nil || r.CostBreakdown != nil || !r.PartialUsage || !r.Output.IsZero() {
				t.Fatalf("route lost or priced: %+v", r)
			}
		}
		if uint64(count) != want {
			t.Fatalf("request rows sum to %d, want %d", count, want)
		}
	}
	check(4)
	check(4)
	if err := os.WriteFile(paths[0], []byte(transcript+`{"sessionId":"s","type":"assistant","message":{"model":"auto","id":"m6"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check(5)
	zone, day := "UTC", "2026-12-25"
	opts.Timezone = &zone
	opts.Range = timeutil.QueryRangeOptions{From: &day, To: &day}
	check(5)
}

func TestQoderRawModelsKeepSessionUsage(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	key := testQoderKey(41)
	ring, err := qoder.NewStaticKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	ctx := qoder.WithKeyRing(t.Context(), ring)
	projects := filepath.Join(root, "qoder-cn", "projects")
	opts := SummaryOptions{DataDir: filepath.Join(root, "data"), Settings: qoderSettings(true), By: aggregate.ByModel, RequireNewRound: true, SourcePlans: []SourcePlan{{Agent: model.QoderCN, Root: projects}}}
	writeQoderStateFixture(t, projects, "p", "s", key, "C:/repo", []string{"C:/repo"}, "", 1, "2026-12-25T08:00:00Z", 100, 5, 40, 10)
	path := filepath.Join(projects, "p", "s.jsonl")
	const raw = `{"type":"assistant","timestamp":"2026-12-24T06:00:05Z","sessionId":"s","message":{"id":"a","model":"dfmodel","usage":{"input_tokens":60,"cache_read_input_tokens":30,"cache_creation_input_tokens":5,"output_tokens":4}}}
{"type":"assistant","timestamp":"2026-12-25T07:00:06Z","sessionId":"s","message":{"id":"b","model":"auto","usage":{"input_tokens":40,"cache_read_input_tokens":10,"cache_creation_input_tokens":0,"output_tokens":6}}}
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	zone := "UTC"
	opts.Timezone = &zone
	check := func() {
		svc := NewService(ServiceConfig{})
		defer svc.Close()
		rep, err := svc.Summary(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Release(rep.QueryID)
		if rep.Totals.Tokens.Total().String() != "115" || rep.Totals.Requests != 2 || len(rep.DataGroups()) != 2 {
			t.Fatalf("want 2 IDs and 115 tokens: %+v", rep.DataGroups())
		}
		limit := 1
		page, err := svc.QueryEvents(ctx, rep.QueryID, query.EventFilter{Limit: &limit})
		if err != nil || page.Total != 2 || len(page.Rows) != 1 || page.Rows[0].TS != "2026-12-25 07:00:06" || page.Rows[0].Model != "auto" {
			t.Fatalf("newest request: %+v %v", page, err)
		}
		first := page.Rows[0]
		page, err = svc.QueryEvents(ctx, rep.QueryID, query.EventFilter{Limit: &limit, Before: &first.Cursor})
		if err != nil || page.Total != 2 || len(page.Rows) != 1 || page.Rows[0].TS != "2026-12-24 06:00:05" || page.Rows[0].Model != "dfmodel" || first.RowID == page.Rows[0].RowID {
			t.Fatalf("second request: %+v %v", page, err)
		}
		for _, g := range rep.DataGroups() {
			if g.Label == nil || g.Requests != 1 || g.Tokens.Total().String() != map[string]string{"dfmodel": "69", "auto": "46"}[*g.Label] {
				t.Fatalf("unexpected per-ID usage %+v", g)
			}
			page, err := svc.QueryEvents(ctx, rep.QueryID, query.EventFilter{Model: &g.Key})
			if err != nil || page.Total != 1 || len(page.Rows) != 1 || page.Rows[0].Model != *g.Label || page.Rows[0].ObservedRequests != 1 || page.Rows[0].Output.String() != g.Tokens.Output.String() ||
				page.Rows[0].PartialUsage {
				t.Fatalf("bad model drill: %+v %v", page, err)
			}
		}
	}
	check()
	check()
	day := "2026-12-24"
	opts.By = aggregate.ByDay
	opts.Range = timeutil.QueryRangeOptions{From: &day, To: &day}
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	rep, err := svc.Summary(ctx, opts)
	if err != nil || rep.Totals.Requests != 1 || rep.Totals.Tokens.Total().String() != "69" {
		t.Fatalf("wrong day: %+v %v", rep.Totals, err)
	}
	defer svc.Release(rep.QueryID)
	page, err := svc.QueryEvents(ctx, rep.QueryID, query.EventFilter{Day: &day})
	if err != nil || page.Total != 1 || len(page.Rows) != 1 || page.Rows[0].Model != "dfmodel" {
		t.Fatalf("day drill: %+v %v", page, err)
	}
}
