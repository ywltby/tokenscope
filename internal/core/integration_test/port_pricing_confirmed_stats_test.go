package integration_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const (
	statsDay       = "2026-05-28"
	statsPriorDay  = "2026-05-27"
	statsHy3       = "tencent/hy3"
	statsHy3Free   = "tencent/hy3:free"
	statsGemma     = "google/gemma-4-26b-a4b-it"
	statsGemmaFree = "google/gemma-4-26b-a4b-it:free"
	statsGemmaKey  = "google/gemma426ba4bit"
)

func confirmedStatsOptions(t *testing.T, root string) report.SummaryOptions {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	opts := aliasReviewOptions(root, aggregate.ByModel)
	opts.SourcePlans = append(opts.SourcePlans, report.SourcePlan{Agent: model.WorkBuddy, Root: filepath.Join(root, "workbuddy")})
	return opts
}

func confirmedStatsClaude(id, timeUTC, raw string, input, output, write, read uint64) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":"cc-session","message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"output_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d}}}`+"\n", timeUTC, id, raw, input, output, write, read)
}

func confirmedStatsWriteClaude(t *testing.T, root string, lines ...string) {
	t.Helper()
	portWrite(t, filepath.Join(root, "claude", "test-project", "cc.jsonl"), strings.Join(lines, ""))
}

func confirmedStatsWorkBuddy(t *testing.T, root string) {
	t.Helper()
	at := aliasReviewStamp(t, statsDay+"T01:00:00Z").UnixMilli()
	portWrite(t, filepath.Join(root, "workbuddy", "test-project", "wb.jsonl"), fmt.Sprintf(`{"type":"function_call","id":"wb-row","sessionId":"wb-session","cwd":"C:/synthetic/wb","timestamp":%d,"providerData":{"messageId":"wb-msg","model":"hy3","rawUsage":{"prompt_tokens":1100,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":100}}}}`+"\n", at))
}

func confirmedStatsSeed(t *testing.T, root string, rows ...history.DailyRollupWrite) {
	t.Helper()
	ctx := t.Context()
	db, err := history.OpenWithClock(ctx, filepath.Join(root, "data", "history.db"), func() time.Time { return time.Date(2026, 5, 28, 12, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	out, err := db.ApplyRollupImport(ctx, rows, history.KeepExisting, history.ImportRunRecord{
		LogicalSource: "ccs", SourcePath: "synthetic", SourceSchema: "test", StartedUTC: statsDay + "T12:00:00Z",
		Status: "committed", ImportRevision: history.ImportRunRevisionSnapshotBoundary,
	}, nil)
	if err != nil || out.Rollups.Inserted != uint64(len(rows)) {
		t.Fatalf("seed rollups: %+v / %v", out, err)
	}
}

func confirmedStatsRollup(t *testing.T, provider, day, raw, fee string, requests uint64, tokens model.TokenCounts) history.DailyRollupWrite {
	t.Helper()
	cost := fee
	if cost == "" {
		cost = "0"
	}
	r := aliasReviewRollup(t, day, raw, cost, requests, tokens)
	r.ProviderID = provider
	if fee == "" {
		r.SourceCostUSD = nil
	}
	return r
}

func confirmedStatsGroup(t *testing.T, groups map[string]aggregate.Group, key, name string) aggregate.Group {
	t.Helper()
	g := groups[key]
	if len(groups) != 1 || g.Label == nil || *g.Label != name {
		t.Fatalf("expected distinct grouping %q / %q, got %+v", key, name, groups)
	}
	return g
}

func confirmedStatsTokens(g aggregate.Group, tok model.TokenCounts) bool {
	u := tok.ToBig()
	return g.Tokens.Input.Cmp(u.Input) == 0 && g.Tokens.Output.Cmp(u.Output) == 0 && g.Tokens.CacheWrite.Cmp(u.CacheWrite) == 0 && g.Tokens.CacheRead.Cmp(u.CacheRead) == 0
}

func confirmedStatsReconcile(t *testing.T, g aggregate.Group, rows []query.EventRow) {
	t.Helper()
	var kept []query.EventRow
	var count uint64
	var tok model.BigTokenCounts
	for _, r := range rows {
		if r.CoveredByRollup != nil {
			continue
		}
		kept = append(kept, r)
		tok = tok.Add(model.BigTokenCounts{Input: r.Input, Output: r.Output, CacheWrite: r.CacheWrite, CacheRead: r.CacheRead})
		if r.Rollup != nil {
			count += r.Rollup.Requests
		} else {
			count++
		}
	}
	if count != g.Requests || tok.Input.Cmp(g.Tokens.Input) != 0 || tok.Output.Cmp(g.Tokens.Output) != 0 || tok.CacheWrite.Cmp(g.Tokens.CacheWrite) != 0 ||
		tok.CacheRead.Cmp(g.Tokens.CacheRead) != 0 || aliasReviewCostSum(t, kept) != portFeeValue(g.TotalCostUSD) {
		t.Fatalf("summary and non-covered drill facts cannot reconcile: %+v / %+v", g, rows)
	}
}

// confirmed_model_stats.rs:1086/1131/1238. Old identity mapping is explicit,
// reads frozen unfiltered evidence and only applies to the first page.
func TestPortConfirmedStatsLegacyModelMappingAndCursor(t *testing.T) {
	for _, mode := range []string{"bare_only", "old_empty_after_ambiguity", "resume"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			opts := confirmedStatsOptions(t, root)
			aliasDrillRawMD(t, root, `[{"id":"opencode-go/spacebunny","name":"Space Bunny","input":1.0,"output":2.0}]`)
			const raw, old = "spacebunny", "opencodego/spacebunny"
			const line1 = "2026-05-28T01:00:00Z"
			a := confirmedStatsClaude("space-1", line1, raw, 100, 20, 0, 0)
			b := confirmedStatsClaude("space-2", "2026-05-28T02:00:00Z", raw, 200, 40, 0, 0)
			s := portModelService(t, opts)
			f := query.EventFilter{}
			oldKey, currentKey := old, raw
			f.Model = &oldKey
			switch mode {
			case "bare_only":
				confirmedStatsWriteClaude(t, root, a)
				view, _ := aliasReviewGroups(t, s, opts)
				aliasReviewDrill(t, s, view, f, 0)
				aliasReviewDrill(t, s, view, query.EventFilter{Model: &currentKey}, 1)
				m, err := s.QueryEventsWithLegacyModel(t.Context(), view.QueryID, f)
				if err != nil || m.Total != 1 || m.ModelFilterMigration == nil || m.ModelFilterMigration.To == nil || *m.ModelFilterMigration.To != raw {
					t.Fatalf("baseline old bare alias mapping failed: %+v / %v", m, err)
				}
				aliasReviewDrill(t, s, view, f, 0)
			case "old_empty_after_ambiguity":
				confirmedStatsWriteClaude(t, root, a)
				prior := opts
				day := statsPriorDay
				prior.Range.From, prior.Range.To = &day, &day
				empty, _ := aliasReviewGroups(t, s, prior)
				c := confirmedStatsClaude("prefixed", "2026-05-28T02:00:00Z", "opencode-go/spacebunny", 100, 20, 0, 0)
				confirmedStatsWriteClaude(t, root, a, c)
				now, _ := aliasReviewGroups(t, s, opts)
				frozen, err := s.QueryEventsWithLegacyModel(t.Context(), empty.QueryID, f)
				if err != nil || frozen.Total != 0 || frozen.ModelFilterMigration == nil || frozen.ModelFilterMigration.To == nil || *frozen.ModelFilterMigration.To != raw {
					t.Fatalf("prior date lost valid frozen migration: %+v / %v", frozen, err)
				}
				for _, str := range []string{old, "no/such-model"} {
					m, err := s.QueryEventsWithLegacyModel(t.Context(), now.QueryID, query.EventFilter{Model: &str})
					if err != nil || m.Total != 2 || m.ModelFilterMigration == nil || m.ModelFilterMigration.To != nil {
						t.Fatalf("unknown or ambiguous key must clear model only: %+v / %v", m, err)
					}
					f.Before = &m.Rows[0].Cursor
					if _, err := s.QueryEventsWithLegacyModel(t.Context(), now.QueryID, f); err == nil {
						t.Fatal("legacy endpoint improperly accepted a resume cursor")
					}
				}
			case "resume":
				confirmedStatsWriteClaude(t, root, a, b)
				now, _ := aliasReviewGroups(t, s, opts)
				one := 1
				f.Limit = &one
				first, err := s.QueryEventsWithLegacyModel(t.Context(), now.QueryID, f)
				if err != nil || first.Total != 2 || len(first.Rows) != 1 {
					t.Fatalf("first page %+v / %v", first, err)
				}
				next, err := s.QueryEvents(t.Context(), now.QueryID, query.EventFilter{Model: &currentKey, Limit: &one, Before: &first.Rows[0].Cursor})
				if err != nil || len(next.Rows) != 1 || next.Rows[0].RecordID == first.Rows[0].RecordID || next.ModelFilterMigration != nil {
					t.Fatalf("normal continuation did not use new key: %+v / %v", next, err)
				}
			}
		})
	}
}

// confirmed_model_stats.rs:940/1201. Specious aliases are ignored without
// discarding prices and legacy version rate semantics.
func TestPortConfirmedStatsInvalidAliasesAndLegacyPricePaths(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	md := filepath.Join(root, "data", "pricing-modelsdev.json")
	aliasDrillRawMD(t, root, `[
	{"id":"openrouter/tencent/hy3-preview","name":"Hy3","canonical_model_id":"tencent/hy3"},
	{"id":"openrouter/tencent/hy3-20260706","name":"Hy3","canonical_model_id":"tencent/hy3"},
	{"id":"openrouter/tencent/hy3:thinking","name":"Hy3","canonical_model_id":"tencent/hy3"},
	{"id":"openrouter/tencent/hy3:","name":"Hy3","canonical_model_id":"tencent/hy3"},
	{"id":"mirror/hy3:free","name":"Hy3","canonical_model_id":false},{"id":"mirror/hy3","name":"Hy3"},{"id":"only/example","name":"Example"},
	{"id":"openrouter/demo/ambiguous:free","canonical_model_id":"demo/ambiguous"},{"id":"openrouter/demo/am-biguous:free","canonical_model_id":"other/ambiguous"},
	{"id":"openrouter/demo/chained:free","canonical_model_id":"demo/chained"},{"id":"openrouter/demo/chained","canonical_model_id":"other/chained"}]`)
	loaded := pricing.Load(pricing.SourcePaths{ModelsDev: md})
	if len(loaded.Warnings()) != 0 {
		t.Fatalf("optional alias diagnostics changed price validity: %+v", loaded.Warnings())
	}
	for raw, key := range map[string]string{"tencent/hy3-preview": "tencent/hy3preview", "tencent/hy3-20260706": "tencent/hy320260706",
		"tencent/hy3:thinking": "tencent/hy3:thinking", "tencent/hy3:": "tencent/hy3:", "mirror/hy3:free": "mirror/hy3:free",
		"mirror/hy3": "tencent/hy3", "example": "example", "demo/ambiguous:free": "demo/ambiguous:free", "demo/chained:free": "demo/chained:free"} {
		if got := loaded.Pricing.StatsModelKey(raw); got != key {
			t.Errorf("%s -> %q, want %q", raw, got, key)
		}
	}
	for _, version := range []int{1, 3, 4} {
		portWrite(t, md, fmt.Sprintf(`{"v":%d,"synced_at":"synthetic","entries":[
			{"id":"openrouter/google/gemma-4-26b-a4b-it","name":"Gemma","input":2.0,"output":5.0,"cache_read":0.0,"canonical_model_id":"google/gemma-4-26b-a4b-it"},
			{"id":"openrouter/google/gemma-4-26b-a4b-it:free","name":"Gemma free","input":0.0,"output":0.0,"cache_read":0.0,"canonical_model_id":false}]}`, version))
		out := pricing.Load(pricing.SourcePaths{ModelsDev: md})
		p := out.Pricing
		if len(out.Warnings()) != 0 || p.ModelsDevResolvableCount() != 2 || p.StatsModelKey(statsGemma) == p.StatsModelKey(statsGemmaFree) {
			t.Fatalf("v%d optional field rejected retained price or fabricated alias: %+v", version, out)
		}
		at := aliasReviewStamp(t, statsDay+"T01:00:00Z")
		tokens := portTokens(1000, 200, 0, 0)
		paid, free := p.Estimate(statsGemma, tokens, at), p.Estimate(statsGemmaFree, tokens, at)
		name, _ := p.DisplayNameForAgent(model.ClaudeCode, statsGemma)
		lookup := p.Lookup(statsGemma)
		if paid == nil || free == nil || paid.Cost.String() != "0.003" || !free.Cost.IsZero() || name != "Gemma 4 26B A4B IT" || lookup == nil {
			t.Fatalf("v%d mismatch; static lookup=%+v; paid %+v, free %+v, canonical label %s", version, lookup, paid, free, name)
		}
		read := lookup.Plan.Base.CacheRead
		if version == 1 && !read.IsUnknown() || version != 1 && (read.Kind != pricing.RateFixed || !read.Value.IsZero()) {
			t.Fatalf("v%d declared cache read rate should distinguish unknown from a fixed zero: %+v", version, read)
		}
	}
}

// confirmed_model_stats.rs:973/1031. A true process restart must recreate
// display/statistics relations from the snapshot without rewriting the
// persisted price index, even when a malformed snapshot cannot supply them.
func TestPortConfirmedStatsSnapshotAliasesSurviveRestart(t *testing.T) {
	const env = "TOKENSCOPE_TEST_CONFIRMED_STATS_SCOPE"
	const phaseEnv = "TOKENSCOPE_TEST_CONFIRMED_STATS_PHASE"
	if child := os.Getenv(env); child != "" {
		phase := os.Getenv(phaseEnv)
		dir, err := filepath.Abs(child)
		if err != nil || dir != child || !strings.HasPrefix(filepath.Base(dir), "ts-go-") || !strings.EqualFold(filepath.Dir(dir), testutil.GoFixtureParent(testutil.CheckoutRoot(t))) {
			t.Fatalf("invalid child fixture root %q", child)
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil || !strings.EqualFold(resolved, dir) {
			t.Fatalf("redirected child fixture: %q / %v", resolved, err)
		}
		path := filepath.Join(dir, "data", "pricing-modelsdev.json")
		var loader pricing.Loader
		out := loader.LoadCached(pricing.SourcePaths{ModelsDev: path}, filepath.Join(dir, "index.json"))
		p := out.Pricing
		if out.CacheHit != strings.HasSuffix(phase, "restart") {
			t.Fatalf("%s did not use expected disk path: %+v", phase, out)
		}
		if strings.HasPrefix(phase, "invalid_") {
			if !strings.Contains(strings.Join(out.Warnings(), "\n"), "models.dev") || p.StatsModelKey(statsGemmaFree) != "google/gemma426ba4bit:free" ||
				p.StatsModelKey(statsGemmaFree) == p.StatsModelKey(statsGemma) || p.StatsModelKey("hy3") != p.StatsModelKey(statsHy3Free) ||
				p.StatsModelKey(aliasReviewBare) != p.StatsModelKey(aliasReviewOfficial) {
				t.Fatalf("invalid snapshot leaked aliases: %+v", out)
			}
			return
		}
		if len(out.Warnings()) != 0 {
			t.Fatalf("valid catalog warning: %+v", out.Warnings())
		}
		for _, raw := range []string{statsGemma, statsGemmaFree, "openrouter/" + statsGemma, "openrouter/" + statsGemmaFree, statsGemmaKey} {
			if got := p.StatsModelKey(raw); got != statsGemmaKey {
				t.Fatalf("%s: %s mapped to %s", phase, raw, got)
			}
		}
		at := aliasReviewStamp(t, statsDay+"T01:00:00Z")
		for raw, want := range map[string]string{statsGemma: "0.003", statsGemmaFree: "0"} {
			q := p.Estimate(raw, portTokens(1000, 200, 0, 0), at)
			if q == nil || q.Cost.String() != want {
				t.Fatalf("%s price=%+v want %s", raw, q, want)
			}
		}
		return
	}
	for _, kind := range []string{"valid_", "invalid_"} {
		root := testutil.RecycledTempDir(t)
		path := filepath.Join(root, "data", "pricing-modelsdev.json")
		raw := `{"synced_at":"synthetic","entries":[
		{"id":"openrouter/google/gemma-4-26b-a4b-it","canonical_model_id":"google/gemma-4-26b-a4b-it","input":2.0,"output":5.0},
		{"id":"openrouter/google/gemma-4-26b-a4b-it:free","canonical_model_id":"google/gemma-4-26b-a4b-it","input":0.0,"output":0.0}],"v":`
		if kind == "valid_" {
			raw += "4}"
		} else {
			raw += `"nonsense"}`
		}
		portWrite(t, path, raw)
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		var seeded string
		for _, phase := range []string{kind + "cold", kind + "restart"} {
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestPortConfirmedStatsSnapshotAliasesSurviveRestart$")
			cmd.Env = append(os.Environ(), env+"="+root, phaseEnv+"="+phase)
			// A child invokes only this test and verifies the supplied
			// independently allocated synthetic path before any load.
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child %s: %v\n%s", phase, err, b)
			}
			b, err := os.ReadFile(filepath.Join(root, "index.json"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(phase, "cold") {
				seeded = string(b)
				if kind == "valid_" && strings.Contains(seeded, "canonical_model_id") {
					t.Fatal("persisted price index included display/stats alias metadata")
				}
			} else if string(b) != seeded {
				t.Fatalf("disk index was rebuilt on %s", phase)
			}
		}
	}
}

// confirmed_model_stats.rs:205/329. Display evidence follows the original
// canonical model even when statistics identity is a verified relay alias.
func TestPortConfirmedStatsFormalLabelAndSameLeafCoverage(t *testing.T) {
	for _, tc := range []struct{ raw, key, name, source string }{
		{aliasReviewOpus, aliasDrillOpusKey, "Claude Opus 4.7", `[{"id":"302ai/claude-opus-4-7","name":"claude-opus-4-7","input":3.0,"output":15.0,"cache_read":1.0},{"id":"anthropic/claude-opus-4-7","name":"Claude Opus 4.7","input":3.0,"output":15.0,"cache_read":1.0}]`},
		{"claude-opus-4-8", "anthropic/claudeopus48", "Claude Opus 4.8", ""},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			opts := confirmedStatsOptions(t, root)
			confirmedStatsWriteClaude(t, root, confirmedStatsClaude("opus-native", statsDay+"T01:00:00Z", tc.raw, 1500, 250, 0, 0))
			confirmedStatsSeed(t, root, confirmedStatsRollup(t, "route", statsDay, tc.raw, "0.5", 2, portTokens(2000, 400, 0, 0)))
			body := tc.source
			if body == "" {
				entries := make([]string, 12)
				for i := range entries {
					entries[i] = fmt.Sprintf(`{"id":"relay-%02d/claude-opus-4-8","name":"Claude Opus 4.8","input":3.0,"output":15.0,"cache_read":1.0}`, i)
				}
				body = "[" + strings.Join(entries, ",") + "]"
			}
			aliasDrillRawMD(t, root, body)
			s := portModelService(t, opts)
			view, groups := aliasReviewGroups(t, s, opts)
			g := confirmedStatsGroup(t, groups, tc.key, tc.name)
			rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &tc.raw}, 2)
			aliasDrillOnlyRollups(t, rows, 1)
			if rows[0].Model != tc.raw || rows[1].Rollup.Label != tc.name || !slices.Equal(rows[1].Rollup.Models, []string{tc.raw}) ||
				portFeeValue(g.SourceCostUSD) != "0.5" || g.Requests != 2 || !confirmedStatsTokens(g, portTokens(2000, 400, 0, 0)) {
				t.Fatalf("official display name or billing changed: %+v / %+v", g, rows)
			}
			confirmedStatsReconcile(t, g, rows)
		})
	}
	const own = "deepseek/deepseek-v4-flash"
	const relay = "sample-lab/deepseek-v4-flash"
	const key = "deepseek/deepseekv4flash"
	const display = "DeepSeek V4 Flash"
	const later = "2026-05-29"
	for _, scenario := range []string{"single", "multiple", "alias-only"} {
		t.Run(scenario, func(t *testing.T) {
			dir := testutil.RecycledTempDir(t)
			opt := confirmedStatsOptions(t, dir)
			events := []string{confirmedStatsClaude("same-leaf-original", statsDay+"T01:00:00Z", own, 1000, 200, 0, 0)}
			ownDaily := confirmedStatsRollup(t, "deepseek", statsDay, own, "0.5", 2, portTokens(2000, 400, 0, 0))
			relayDaily := confirmedStatsRollup(t, "sample-lab", later, relay, "0.25", 1, portTokens(600, 120, 0, 0))
			daily := []history.DailyRollupWrite{ownDaily}
			if scenario != "single" {
				events = append(events, confirmedStatsClaude("same-leaf-alias", later+"T01:00:00Z", relay, 500, 100, 0, 0))
			}
			if scenario == "multiple" {
				daily = []history.DailyRollupWrite{relayDaily, ownDaily}
				slices.Reverse(events)
			}
			if scenario == "alias-only" {
				daily = []history.DailyRollupWrite{relayDaily}
			}
			confirmedStatsWriteClaude(t, dir, events...)
			confirmedStatsSeed(t, dir, daily...)
			aliasDrillRawMD(t, dir, `[{"id":"deepseek/deepseek-v4-flash","name":"Snapshot Channel Flash","input":1.0,"output":2.0},{"id":"sample-lab/deepseek-v4-flash","name":"Sample Lab Flash","canonical_model_id":"deepseek/deepseek-v4-flash","input":3.0,"output":4.0}]`)
			s := portModelService(t, opt)
			view, groups := aliasReviewGroups(t, s, opt)
			g := confirmedStatsGroup(t, groups, key, display)
			total := uint64(2)
			queries := []string{own, relay}
			if scenario == "multiple" {
				total = 4
			}
			if scenario == "alias-only" {
				total = 3
				queries = []string{key}
			}
			for _, raw := range queries {
				rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &raw}, total)
				var fees, models []string
				haveOriginal := false
				for _, r := range rows {
					if r.Rollup == nil && (r.CostBreakdown == nil || r.CostBreakdown.Matched == nil ||
						!r.CostBreakdown.Matched.Official || r.CostBreakdown.Matched.RawKey != own) {
						t.Fatalf("stats alias replaced official pricing basis: %+v", r.CostBreakdown)
					}
					if r.CostUSD != nil {
						fees = append(fees, r.CostUSD.String())
					}
					if r.Rollup != nil {
						if r.Rollup.Label != display || len(r.Rollup.Models) != 1 {
							t.Fatalf("alias replaced official row label/raw origin: %+v", r.Rollup)
						}
						models = append(models, r.Rollup.Models[0])
					} else if r.Model == own {
						haveOriginal = true
						if scenario != "alias-only" && (r.CoveredByRollup == nil || *r.CoveredByRollup != statsDay) {
							t.Fatal("original model coverage lost")
						}
					} else if r.Model == relay && scenario == "multiple" && r.CoveredByRollup != nil {
						t.Fatal("future source-day incorrectly covered relay request")
					}
				}
				// Official input 1 / output 2 wins over the relay's 3 / 4;
				// recorded CCS amounts and raw coverage identities stay intact.
				wantFees, wantModels, source := []string{"0.0014", "0.5"}, []string{own}, "0.5"
				if scenario == "multiple" {
					wantFees = []string{"0.0007", "0.0014", "0.25", "0.5"}
					wantModels = []string{own, relay}
					source = "0.75"
				}
				if scenario == "alias-only" {
					wantFees = []string{"0.0007", "0.0014", "0.25"}
					wantModels = []string{relay}
					source = "0.25"
				}
				slices.Sort(models)
				if !haveOriginal || !slices.Equal(fees, wantFees) || !slices.Equal(models, wantModels) || portFeeValue(g.SourceCostUSD) != source {
					t.Fatalf("raw coverage/naming separation failed %s: %+v / %+v", raw, g, rows)
				}
				confirmedStatsReconcile(t, g, rows)
			}
		})
	}
}

// confirmed_model_stats.rs:522/576. Stats groups span WorkBuddy and CCS
// without reclassifying coverage or passing the paid stats key into pricing.
func TestPortConfirmedStatsHy3CrossSourcePricesAndCoverage(t *testing.T) {
	for _, mode := range []string{"snapshot_online", "offline_four_facts"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			opts := confirmedStatsOptions(t, root)
			confirmedStatsWorkBuddy(t, root)
			online := mode == "snapshot_online"
			if online {
				confirmedStatsSeed(t, root, confirmedStatsRollup(t, "route", statsDay, statsHy3Free, "1.25", 3, portTokens(3000, 600, 90, 200)))
				aliasDrillRawMD(t, root, `[{"id":"tencent-tokenhub/hy3","name":"Hy3","input":2.0,"output":5.0,"cache_read":1.0},{"id":"openrouter/tencent/hy3:free","name":"Hy3","input":0.0,"output":0.0,"cache_read":0.0}]`)
			} else {
				confirmedStatsWriteClaude(t, root,
					confirmedStatsClaude("covered", statsDay+"T02:00:00Z", statsHy3Free, 100, 50, 0, 10),
					confirmedStatsClaude("paid", statsDay+"T03:00:00Z", statsHy3, 700, 300, 0, 40),
					confirmedStatsClaude("unknown", statsDay+"T04:00:00Z", statsHy3, 0, 0, 150, 0),
					confirmedStatsClaude("free", statsDay+"T13:00:00Z", statsHy3Free, 200, 80, 5, 20))
				opts.PricingPaths.External = filepath.Join(root, "data", "pricing.toml")
				portWrite(t, opts.PricingPaths.External, "[[model]]\nprefix='tencent/hy3'\ninput=2.0\noutput=5.0\ncache_read=1.0\n"+
					"[[model]]\nprefix='tencent/hy3:free'\ninput=0.0\noutput=0.0\ncache_write=0.0\ncache_read=0.0\n")
				confirmedStatsSeed(t, root,
					confirmedStatsRollup(t, "paid-discarded", statsDay, statsHy3, "99.0", 1, portTokens(700, 300, 0, 40)),
					confirmedStatsRollup(t, "free-with-source", statsDay, statsHy3Free, "1.25", 3, portTokens(3000, 600, 90, 200)),
					confirmedStatsRollup(t, "paid-prior", statsPriorDay, statsHy3, "", 2, portTokens(600, 100, 0, 40)),
					confirmedStatsRollup(t, "free-prior", statsPriorDay, statsHy3Free, "", 2, portTokens(500, 50, 10, 20)))
			}
			s := portModelService(t, opts)
			view, groups := aliasReviewGroups(t, s, opts)
			g := confirmedStatsGroup(t, groups, statsHy3, "Hy3")
			if online {
				if g.Requests != 4 || !confirmedStatsTokens(g, portTokens(4000, 800, 90, 300)) || g.CostUSD.String() != "0.0031" || portFeeValue(g.SourceCostUSD) != "1.25" {
					t.Fatalf("cross-app Hy3 alias affected amounts/buckets: %+v", g)
				}
				for _, raw := range []string{"hy3", statsHy3, statsHy3Free} {
					rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &raw}, 2)
					r := rows[1].Rollup
					if rows[0].Agent != model.WorkBuddy || rows[0].Model != "hy3" || rows[0].CoveredByRollup != nil || r == nil || r.Source != "ccs" ||
						r.Day != statsDay || r.Requests != 3 || r.Label != "Hy3" || !slices.Equal(r.Models, []string{statsHy3Free}) {
						t.Fatalf("cross-source raw evidence changed for %q: %+v / %+v", raw, rows, r)
					}
					confirmedStatsReconcile(t, g, rows)
				}
				return
			}
			if g.Requests != 11 || !confirmedStatsTokens(g, portTokens(6000, 1330, 255, 420)) || g.UnknownTokens.CacheWrite.String() != "150" ||
				g.UnknownTokens.Total().String() != "150" || !g.CostPartiallyUnknown || g.CostUSD.String() != "0.00778" ||
				portFeeValue(g.SourceCostUSD) != "1.25" || portFeeValue(g.TotalCostUSD) != "1.25778" ||
				view.RollupCoverage.DetailSelectedBuckets != 1 || view.RollupCoverage.CoveredBuckets != 1 || view.RollupCoverage.RollupBuckets != 2 {
				t.Fatalf("aggregate covered billable facts incorrectly: %+v / %+v", g, view.RollupCoverage)
			}
			var rows []query.EventRow
			var before *string
			cursorSet := map[string]bool{}
			one := 1
			ids := []string{"hy3", statsHy3Free, statsHy3}
			for i := 0; i < 7; i++ {
				raw := ids[i%len(ids)]
				page, err := s.QueryEvents(t.Context(), view.QueryID, query.EventFilter{Model: &raw, Limit: &one, Before: before})
				if err != nil || page.Total != 7 || len(page.Rows) != 1 || cursorSet[page.Rows[0].Cursor] {
					t.Fatalf("one-item cross-alias pagination gap/duplicate: %+v / %v", page, err)
				}
				row := page.Rows[0]
				cursorSet[row.Cursor] = true
				before = &row.Cursor
				rows = append(rows, row)
			}
			raw, preview, day := statsHy3, "tencent/hy3-preview", statsDay
			last, err := s.QueryEvents(t.Context(), view.QueryID, query.EventFilter{Model: &raw, Before: before})
			if err != nil || len(last.Rows) != 0 {
				t.Fatalf("end of same-model paging %+v / %v", last, err)
			}
			for _, f := range []query.EventFilter{{Model: &preview, Before: before}, {Model: &raw, Day: &day, Before: before}} {
				if _, err := s.QueryEvents(t.Context(), view.QueryID, f); err == nil {
					t.Fatal("different model/day drill reused cursor")
				}
			}
			byID := map[string]query.EventRow{}
			for _, r := range rows[:5] {
				byID[r.RecordID] = r
			}
			paid, free, unknown, covered := byID["paid"], byID["free"], byID["unknown"], byID["covered"]
			if paid.Model != statsHy3 || paid.CoveredByRollup != nil || portFeeValue(paid.CostUSD) != "0.00294" ||
				free.Model != statsHy3Free || free.CoveredByRollup != nil || portFeeValue(free.CostUSD) != "0" || free.CostBreakdown == nil ||
				!free.CostBreakdown.Complete || free.CostBreakdown.CachePriceZeroEstimated || !free.CostBreakdown.Unknown.Total().IsZero() ||
				unknown.CoveredByRollup != nil || unknown.CostBreakdown == nil || unknown.CostBreakdown.Complete || unknown.CostBreakdown.Unknown.CacheWrite != 150 ||
				covered.CoveredByRollup == nil || *covered.CoveredByRollup != statsDay {
				t.Fatalf("incorrect paid/free/unknown/covered raw observations: %+v", byID)
			}
			today, prior := rows[5], rows[6]
			if today.Rollup == nil || today.TS != statsDay || today.Rollup.Requests != 3 || !slices.Equal(today.Rollup.Models, []string{statsHy3Free}) ||
				portFeeValue(today.Rollup.SourceCostUSD) != "1.25" || prior.Rollup == nil || prior.TS != statsPriorDay || prior.Rollup.Requests != 4 ||
				!slices.Equal(prior.Rollup.Models, []string{statsHy3, statsHy3Free}) || portFeeValue(prior.Rollup.TotalCostUSD) != "0.00174" {
				t.Fatalf("source rows used wrong per-rate coverage: %+v / %+v", today, prior)
			}
			confirmedStatsReconcile(t, g, rows)
			freeKey := statsHy3Free
			dayRows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &freeKey, Day: &day}, 6)
			for _, r := range dayRows {
				if !strings.HasPrefix(r.TS, day) {
					t.Fatalf("day drill leaked neighboring day: %+v", r)
				}
			}
			for _, tc := range []struct {
				agent     model.AgentKind
				date      string
				req, rows uint64
				tokens    model.TokenCounts
				cost      string
			}{
				{model.WorkBuddy, statsDay, 1, 1, portTokens(1000, 200, 0, 100), "0.0031"},
				{model.ClaudeCode, statsDay, 6, 5, portTokens(3900, 980, 245, 260), "1.25294"},
				{model.ClaudeCode, statsPriorDay, 4, 1, portTokens(1100, 150, 10, 60), "0.00174"},
			} {
				scoped := opts
				scoped.Agent, scoped.Range.From, scoped.Range.To = &tc.agent, &tc.date, &tc.date
				view, groups := aliasReviewGroups(t, s, scoped)
				g := confirmedStatsGroup(t, groups, statsHy3, "Hy3")
				if g.Requests != tc.req || !confirmedStatsTokens(g, tc.tokens) || portFeeValue(g.TotalCostUSD) != tc.cost {
					t.Fatalf("wrong scoped Hy3 aggregate: %+v", g)
				}
				rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &raw}, tc.rows)
				for _, r := range rows {
					if r.Agent != tc.agent || !strings.HasPrefix(r.TS, tc.date) {
						t.Fatalf("scope leaked an app/date: %+v", r)
					}
				}
				confirmedStatsReconcile(t, g, rows)
			}
		})
	}
}

// confirmed_model_stats.rs:830. Real sync must preserve explicit claims.
// Competing names and order cannot affect cost or grouped raw spellings.
func TestPortConfirmedStatsGemmaClaimsAreExplicitNotOrderOrCount(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	opts := confirmedStatsOptions(t, root)
	path := filepath.Join(root, "data", "pricing-modelsdev.json")
	body := `{
		"openrouter":{"models":{
		"google/gemma-4-26b-a4b-it":{"name":"Gemma 4 26B A4B","canonical_model_id":"google/gemma-4-26b-a4b-it","cost":{"input":2.0,"output":5.0}},
		"google/gemma-4-26b-a4b-it:free":{"name":"Gemma 4 26B A4B (free)","canonical_model_id":"google/gemma-4-26b-a4b-it","cost":{"input":0.0,"output":0.0}}}},
		"deepinfra":{"models":{"google/gemma-4-26B-A4B-it":{"name":"Gemma 4 26B A4B","canonical_model_id":"google/gemma-4-26b-a4b-it","cost":{"input":2.0,"output":5.0}}}},
		"other":{"models":{"gemma-4-26b-a4b-it":{"name":"Gemma 4 26B A4B","cost":{"input":1.0}}}}}`
	if _, err := modelsdev.SyncWithBody(path, []byte(body), statsDay+"T12:00:00Z"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot map[string]json.RawMessage
	if err := json.Unmarshal(b, &snapshot); err != nil {
		t.Fatal(err)
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(snapshot["entries"], &entries); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range entries {
		var e struct {
			Canonical string `json:"canonical_model_id"`
		}
		if err := json.Unmarshal(r, &e); err != nil {
			t.Fatal(err)
		}
		if e.Canonical == statsGemma {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("sync did not preserve three valid canonical claims: %s", b)
	}
	routes := []string{statsGemma, statsGemmaFree, "deepinfra/google/gemma-4-26B-A4B-it"}
	var lines []string
	for i, r := range routes {
		lines = append(lines, confirmedStatsClaude(fmt.Sprintf("gemma-%d", i), fmt.Sprintf("%sT01:0%d:00Z", statsDay, i), r, 1000, 200, 0, 0))
	}
	confirmedStatsWriteClaude(t, root, lines...)
	s := portModelService(t, opts)
	key := statsGemmaFree
	for i := 0; i < 3; i++ {
		view, groups := aliasReviewGroups(t, s, opts)
		g := confirmedStatsGroup(t, groups, statsGemmaKey, "Gemma 4 26B A4B IT")
		rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &key}, 3)
		if g.Requests != 3 {
			t.Fatalf("verified routes unexpectedly split: %+v", groups)
		}
		for n, fee := range []string{"0.003", "0", "0.003"} {
			if rows[n].Model != routes[2-n] || portFeeValue(rows[n].CostUSD) != fee {
				t.Fatalf("price or raw ID changed by aliases: %+v", rows)
			}
		}
		confirmedStatsReconcile(t, g, rows)
		if i == 0 {
			for j := 0; j < 24; j++ {
				entries = append(entries, json.RawMessage(fmt.Sprintf(`{"id":"noise-%d/gemma-4-26b-a4b-it","name":"Gemma 4 26B A4B","input":2.0,"output":5.0}`, j)))
			}
		}
		slices.Reverse(entries)
		snapshot["entries"], err = json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		b, err = json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		portWrite(t, path, string(b))
	}
	p := pricing.Load(pricing.SourcePaths{ModelsDev: path}).Pricing
	// The bare ID is unique. The other publisher supplies a distinct
	// formal name ("Gemma 4 26B A4B" without "IT") and no alias.
	if p.StatsModelKey(statsGemmaKey) != statsGemmaKey || p.StatsModelKey("other/gemma-4-26b-a4b-it") != "other/gemma426ba4bit" ||
		p.StatsModelKey("gemma-4-26b-a4b-it") != statsGemmaKey {
		t.Fatal("exact unique catalog identity lost in a crowded snapshot")
	}
	offline := pricing.New()
	if offline.StatsModelKey(statsGemma) == offline.StatsModelKey(statsGemmaFree) || offline.StatsModelKey("hy3") != offline.StatsModelKey(statsHy3Free) ||
		offline.StatsModelKey(aliasReviewBare) != offline.StatsModelKey(aliasReviewOfficial) {
		t.Fatal("only fixed offline relations may survive loss of the snapshot")
	}
}
