package integration_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortAutomaticCollectionReuseByScopeAndGeneration(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	src, data := filepath.Join(root, "claude"), filepath.Join(root, "owned")
	plans := []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}, {Agent: model.Codex, Root: filepath.Join(root, "codex")}}
	all := portReportOptions(data, plans)
	tracker := collectionstatus.New()
	s := report.NewService(report.ServiceConfig{Tracker: tracker})
	defer s.Close()
	ctx := t.Context()
	base, changed, err := s.CollectOnly(ctx, all)
	if err != nil || changed {
		t.Fatalf("empty collection committed facts %d %v %v", base, changed, err)
	}
	add := func(id string, tokens int) {
		portWrite(t, filepath.Join(src, "synthetic", id+".jsonl"), portClaudeLine(id, tokens, "C:/synthetic/proj"))
	}
	add("collected", 10)
	first, changed, err := s.CollectOnly(ctx, all)
	if err != nil || !changed || first <= base || !tracker.Snapshot().Changed || tracker.Snapshot().LatestGeneration == nil || *tracker.Snapshot().LatestGeneration != first {
		t.Fatalf("collection status not tied to committed generation: %d %v %v %+v", first, changed, err, tracker.Snapshot())
	}
	if warm, changed, err := s.CollectOnly(ctx, all); err != nil || changed || warm != first || tracker.Snapshot().Changed {
		t.Fatalf("unchanged cache must preserve generation %d %v %v", warm, changed, err)
	}
	seq := tracker.Snapshot().RunID
	add("not-yet-visible", 99)
	inspect := func(opts report.SummaryOptions, collect bool, n uint64) (query.QueryHandle, report.SummaryReport) {
		t.Helper()
		h, err := s.QueryBegin(ctx, opts, collect)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Release(h.QueryID) })
		r, err := s.QuerySummary(ctx, h.QueryID)
		if err != nil || r.Totals.Requests != n {
			t.Fatalf("unexpected read scope: got %+v %v, expected %d", r.Totals, err, n)
		}
		return h, r
	}
	for _, app := range []model.AgentKind{model.ClaudeCode, model.Codex} {
		filtered := all
		filtered.Agent, filtered.Trigger = &app, report.Auto
		n := uint64(1)
		if app == model.Codex {
			n = 0
		}
		h, r := inspect(filtered, false, n)
		if h.Generation != first || tracker.Snapshot().RunID != seq || len(r.Sources) != 1 || r.Sources[0].Agent != app {
			t.Fatalf("agent switch should reuse all snapshot: %+v %+v", h, r.Sources)
		}
	}
	if h, full := inspect(all, false, 1); len(full.Sources) != 2 || h.Generation != first || tracker.Snapshot().RunID != seq {
		t.Fatalf("filtered view mutated the original all-app cache %+v", full.Sources)
	}
	app := model.ClaudeCode
	filtered := all
	filtered.Agent = &app
	manual, _ := inspect(filtered, true, 2)
	if st := tracker.Snapshot(); manual.Generation <= first || st.Trigger == nil || *st.Trigger != report.Manual {
		t.Fatalf("manual collect/read didn't commit fresh generation %+v %+v", manual, st)
	}
	add("after-filtered", 3)
	all.Trigger = report.Auto
	auto, _ := inspect(all, false, 3)
	if st := tracker.Snapshot(); auto.Generation <= manual.Generation || st.Trigger == nil || *st.Trigger != report.Auto {
		t.Fatalf("filtered cache must not claim all apps %+v %+v", auto, st)
	}
	// Changing the root aggregate footprint must reread new logs while it
	// preserves the three already-owned facts from the previous root.
	moved := filepath.Join(root, "moved")
	portWrite(t, filepath.Join(moved, "synthetic", "added.jsonl"), portClaudeLine("new-root", 20, "C:/synthetic/new"))
	all.SourcePlans = []report.SourcePlan{{Agent: model.ClaudeCode, Root: moved}}
	if h, _ := inspect(all, false, 4); h.Generation <= auto.Generation {
		t.Fatalf("mismatched scope reused old cache %+v", h)
	}
	all.DataDir = filepath.Join(root, "independent-empty-cache")
	inspect(all, false, 1)
}

func TestPortAutomaticCollectionWarningsAndRefreshedPriceRemainFrozen(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data := filepath.Join(root, "owned")
	claude, codex := filepath.Join(root, "missing-claude"), filepath.Join(root, "missing-codex")
	path := filepath.Join(data, "pricing.toml")
	portWrite(t, path, "[invalid")
	s := portService(t)
	ctx := t.Context()
	o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}, {Agent: model.Codex, Root: codex}})
	get := func(opts report.SummaryOptions, collect bool) (query.QueryHandle, report.SummaryReport) {
		t.Helper()
		h, err := s.QueryBegin(ctx, opts, collect)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Release(h.QueryID) })
		r, err := s.QuerySummary(ctx, h.QueryID)
		if err != nil {
			t.Fatal(err)
		}
		return h, r
	}
	all, original := get(o, true)
	has := func(w []string, fragment string) bool {
		return slices.ContainsFunc(w, func(x string) bool { return strings.Contains(x, fragment) })
	}
	if !has(original.Warnings, "missing-claude") || !has(original.Warnings, "missing-codex") || !has(original.Warnings, "pricing.toml") {
		t.Fatalf("source and global warning attribution %+v", original.Warnings)
	}
	for _, c := range []struct {
		app        model.AgentKind
		own, other string
	}{{model.ClaudeCode, "missing-claude", "missing-codex"}, {model.Codex, "missing-codex", "missing-claude"}} {
		get(o, true)
		pick := o
		pick.Agent, pick.Trigger = &c.app, report.Auto
		_, auto := get(pick, false)
		pick.Trigger = report.Manual
		_, manual := get(pick, true)
		if !has(auto.Warnings, c.own) || has(auto.Warnings, c.other) || !has(auto.Warnings, "pricing.toml") || !slices.Equal(auto.Warnings, manual.Warnings) {
			t.Fatalf("scoped warning mismatch auto=%v manual=%v", auto.Warnings, manual.Warnings)
		}
	}
	got, err := s.QuerySummary(ctx, all.QueryID)
	if err != nil || !slices.Equal(got.Warnings, original.Warnings) {
		t.Fatalf("published warnings changed: %v -> %v %v", original.Warnings, got.Warnings, err)
	}
	portWrite(t, filepath.Join(claude, "repository", "log.jsonl"), `{"type":"assistant","timestamp":"2026-07-11T12:00:00Z","sessionId":"s","message":{"id":"same","model":"synthetic","usage":{"input_tokens":1000000}}}`)
	portWrite(t, path, "[[model]]\nprefix='synthetic'\ninput=1\n")
	old, oldResult := get(o, true)
	portWrite(t, path, "[[model]]\nprefix='synthetic'\ninput=9.0\n")
	manual, manualResult := get(o, true)
	o.Trigger = report.Auto
	auto, autoResult := get(o, false)
	frozen, err := s.QuerySummary(ctx, old.QueryID)
	if err != nil || oldResult.Totals.CostUSD.String() != "1" || frozen.Totals.CostUSD.String() != "1" ||
		manualResult.Totals.CostUSD.String() != "9" || autoResult.Totals.CostUSD.String() != "9" || manual.PricingRevision != auto.PricingRevision ||
		manual.PricingRevision == old.PricingRevision || auto.Generation != manual.Generation {
		t.Fatalf("auto view failed to reuse manually refreshed exact price: old %s manual %s auto %s frozen %s, %v",
			oldResult.Totals.CostUSD, manualResult.Totals.CostUSD, autoResult.Totals.CostUSD, frozen.Totals.CostUSD, err)
	}
}
