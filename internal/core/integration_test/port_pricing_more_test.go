package integration_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const tierBase = "\n[[model]]\nprefix = \"m\"\ninput = 3.0\noutput = 15.0\ncache_write = 3.75\ncache_write_5m = 3.75\ncache_write_1h = 6.0\n"
const segmentBase = "\n[[model.segment]]\nlabel = \">200K\"\nmin_tokens = 200_000\ninput = 6.0\n"
const periodBase = "\n[[model.schedule]]\nlabel = \"peak\"\ntimezone = \"UTC\"\ncache_write = 3.75\ncache_write_5m = 3.75\ncache_write_1h = 6.0\n\n[[model.schedule.period]]\nstart_time = \"00:00\"\nend_time = \"23:59\"\n"

const (
	bothTiers    = "cache_write_5m = 7.5\ncache_write_1h = 12.0\n"
	partialTiers = "cache_write_5m = 7.5\n"
	blockedTiers = "cache_write = 9.0\n"
)

// n18_cache_tier_pricing.rs:365,409,443,476. Keep the original fixture amounts
// and deliberately corroborate the flat write count when the 1h sub-line fails.
func TestPortN18SegmentCacheTierEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, extension, cost, rate5 string
		w5, w1, unknown              int
		complete, matchedSegment     bool
	}{
		{"below_threshold", bothTiers, "0.51", "3.75", 40000, 60000, 0, true, false},
		{"own_tiers", bothTiers, "20.4", "7.5", 800000, 1200000, 0, true, true},
		{"inherit_unchanged_write", "", "9.75", "3.75", 1000000, 1000000, 0, true, true},
		{"merged_override_blocks_lower_tiers", blockedTiers, "0", "", 1000000, 1000000, 2000000, false, true},
		{"no_cross_layer_partial_tier_mix", partialTiers, "7.5", "7.5", 1000000, 1000000, 1000000, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcome := portTierPricing(t, segmentBase+tc.extension)
			used := tierCounts(tc.w5, tc.w1)
			got := tierResult(t, outcome, used, tc.cost, tc.complete, uint64(tc.unknown), tc.rate5)
			if (got.SegmentLabel != nil) != tc.matchedSegment || tc.matchedSegment && *got.SegmentLabel != ">200K" {
				t.Fatalf("segment label=%v, expected high segment=%t", got.SegmentLabel, tc.matchedSegment)
			}
		})
	}
}

// n18_cache_tier_pricing.rs:1181,1220,1256. The active period's merged write
// override blocks inherited tiers, but a period that does not override inherits.
func TestPortN18PeriodCacheTierEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, extension, cost, rate5 string
		unknown                      uint64
		complete                     bool
	}{
		{"block_lower_tiers", blockedTiers, "0", "", 2000000, false},
		{"inherit_schedule_tiers", "", "9.75", "3.75", 0, true},
		{"use_period_own_tiers", blockedTiers + bothTiers, "19.5", "7.5", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cost := tierResult(t, portTierPricing(t, periodBase+tc.extension), tierCounts(1000000, 1000000), tc.cost, tc.complete, tc.unknown, tc.rate5)
			if cost.Matched == nil || cost.Matched.ScheduleLabel == nil || *cost.Matched.ScheduleLabel != "peak" {
				t.Fatalf("matched active schedule=%+v", cost.Matched)
			}
		})
	}
}

func portTierPricing(t *testing.T, child string) *pricing.Pricing {
	t.Helper()
	p := filepath.Join(testutil.RecycledTempDir(t), "pricing.toml")
	portWrite(t, p, tierBase+child)
	got := pricing.Load(pricing.SourcePaths{External: p})
	if got.ExternalHealth.Health != pricing.SourceOK || len(got.Diagnostics) != 0 {
		t.Fatalf("bad fixture sources: state=%+v diagnostics=%v", got.ExternalHealth, got.Diagnostics)
	}
	return got.Pricing
}

func tierCounts(w5, w1 int) model.TokenCounts {
	return model.TokenCounts{CacheWrite: uint64(w5 + w1), CacheWrite5m: uint64(w5), CacheWrite1h: uint64(w1), CacheWriteSplitKnown: true}
}

func tierResult(t *testing.T, p *pricing.Pricing, used model.TokenCounts, cost string, complete bool, unknown uint64, rate5 string) *pricing.CostEstimate {
	t.Helper()
	got := p.Estimate("m", used, time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC))
	if got == nil || got.Cost.String() != cost || got.Complete != complete ||
		got.Unknown.CacheWrite != unknown || got.CacheWriteSplitEstimated {
		t.Fatalf("estimate=%+v want cost=%s complete=%t unknown flat write=%d without estimation", got, cost, complete, unknown)
	}
	if rate5 != "" {
		ok := false
		for _, line := range got.Lines {
			if line.Kind == pricing.CostCacheWrite5m && line.Tokens == used.CacheWrite5m && line.Priced &&
				line.UnitPrice != nil && line.UnitPrice.String() == rate5 {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("missing exact priced 5m line %s in %+v", rate5, got.Lines)
		}
	}
	return got
}

// model_identity_contract.rs:398,441,474. Actual model snapshot bytes travel
// through the same enabled loader as offline sessions, not through a fake resolver.
func TestPortModelNamesOfficialConfirmedAndUnrelatedChannels(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      map[string]string
	}{
		{
			"official_id_copy_allows_confirmed_formal_name",
			portMDOfficialCopy,
			map[string]string{"anthropic/claude-opus-4-7": "Claude Opus 4.7", "claude-opus-4-7": "Claude Opus 4.7"},
		},
		{
			"official_name_beats_lexicographically_earlier_channel",
			portMDOfficialName,
			map[string]string{"anthropic/claude-opus-4-7": "Claude Opus 4.7", "claude-opus-4-7": "Claude Opus 4.7", "302ai/claude-opus-4-7": "Claude Opus 4.7"},
		},
		{
			"own_unnamed_channel_and_ambiguous_leaf_never_borrow",
			portMDUnrelatedNames,
			map[string]string{"author-a/demo-1": "Demo 1", "author-b/demo-1": "Demo 1 Pro", "author-c/demo-1": "", "demo-1": ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(testutil.RecycledTempDir(t), "pricing-modelsdev.json")
			if _, err := modelsdev.SyncWithBody(path, []byte(tc.raw), "2026-11-01T08:30:00Z"); err != nil {
				t.Fatal(err)
			}
			p := pricing.Load(pricing.SourcePaths{ModelsDev: path}).Pricing
			for raw, want := range tc.want {
				got, ok := p.DisplayNameForAgent(model.ClaudeCode, raw)
				if got != want || ok != (want != "") {
					t.Errorf("display %q = %q/%t, want %q", raw, got, ok, want)
				}
			}
		})
	}
}

const portMDOfficialCopy = `{"anthropic":{"models":{"claude-opus-4-7":{"name":"claude-opus-4-7","cost":{"input":3,"output":15}}}},"abacus":{"models":{"claude-opus-4-7":{"name":"Claude Opus 4.7","canonical_model_id":"anthropic/claude-opus-4-7","cost":{"input":3,"output":15}}}}}`
const portMDOfficialName = `{"302ai":{"models":{"claude-opus-4-7":{"name":"Claude 4.7 Opus","cost":{"input":3,"output":15}}}},"anthropic":{"models":{"claude-opus-4-7":{"name":"Claude Opus 4.7","cost":{"input":3,"output":15}}}}}`
const portMDUnrelatedNames = `{"author-a":{"models":{"demo-1":{"name":"Demo 1","cost":{"input":3,"output":15}}}},"author-b":{"models":{"demo-1":{"name":"Demo 1 Pro","cost":{"input":3,"output":15}}}},"author-c":{"models":{"demo-1":{"cost":{"input":3,"output":15}}}}}`

// partial_pricing.rs:test_partial_cost_totals. An actual persisted Codex scan
// covers assumed-zero cache, fully known rows, and unpriced models together.
// The report subtotal and the underlying row's estimate must be identical.
func TestPortPartialPricingReportAndDrillAgree(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data, sessions := filepath.Join(root, "data"), filepath.Join(root, "synthetic-codex")
	portWrite(t, filepath.Join(data, "pricing-modelsdev.json"), `{"v":2,"synced_at":"t","entries":[{"id":"gpt-5.6-sol","name":null,"input":1.0,"output":2.0}]}`)
	portWrite(t, filepath.Join(sessions, "2026", "07", "rollout-a.jsonl"), `{"timestamp":"2026-07-17T15:50:00.000Z","type":"session_meta","payload":{"id":"sess-a","session_id":"sess-a","cwd":"C:\\work\\alpha","model_provider":"custom"}}
{"timestamp":"2026-07-17T15:58:00.000Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-5.6-sol","cwd":"C:\\work\\alpha"}}
{"timestamp":"2026-07-17T15:59:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1000,"output_tokens":100,"cached_input_tokens":200,"cache_write_input_tokens":50,"reasoning_output_tokens":40,"total_tokens":1100}}}}
{"timestamp":"2026-07-17T16:08:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1000,"output_tokens":100,"cached_input_tokens":200,"cache_write_input_tokens":50,"reasoning_output_tokens":40,"total_tokens":1100}}}}
{"timestamp":"2026-07-17T15:59:30.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":0,"output_tokens":0,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":500}}}}
{"timestamp":"2026-07-17T16:01:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":5,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":15}}}}
{"timestamp":"2026-07-17T16:02:00.000Z","type":"token_usage_record","payload":{"session_id":"sess-a","thread_id":"sess-a","turn_id":"t1","root_turn_id":"t1","response_id":"resp-1","usage":{"input_tokens":1,"output_tokens":1,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":2},"turn_token_usage":{},"thread_token_usage":{}}}
{"timestamp":"2026-07-17T16:02:01.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1,"output_tokens":1,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":2}}}}
not json at all
{"timestamp":"2026-07-17T16:03:00.000Z","type":"session_meta","payload":{"id":"sess-b","session_id":"sess-b","cwd":"C:\\work\\beta"}}
{"timestamp":"2026-07-17T16:04:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":9,"output_tokens":9,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":18}}}}
{"timestamp":"2026-07-17T16:05:00.000Z","type":"turn_context","payload":{"turn_id":"t2","model":"gpt-5.5","cwd":"C:\\work\\beta"}}
{"timestamp":"2026-07-17T16:06:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"output_tokens":3,"cached_input_tokens":2,"cache_write_input_tokens":0,"reasoning_output_tokens":3,"total_tokens":10}}}}
{"timestamp":"2026-07-17T16:07:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":5,"output_tokens":5,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":11}}}}
`)
	portWrite(t, filepath.Join(sessions, "2026", "07", "rollout-b.jsonl"), `{"timestamp":"2026-07-18T02:00:00.000Z","type":"session_meta","payload":{"id":"sess-c","session_id":"sess-c","cwd":"C:\\work\\alpha","model_provider":"openai"}}
{"timestamp":"2026-07-18T02:01:00.000Z","type":"turn_context","payload":{"turn_id":"t3","model":"gpt-5.4","cwd":"C:\\work\\alpha"}}
{"timestamp":"2026-07-18T02:02:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":50,"cached_input_tokens":20,"cache_write_input_tokens":0,"reasoning_output_tokens":10,"total_tokens":150}}}}
`)
	freeze := time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC)
	service := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return freeze }})
	t.Cleanup(func() { _ = service.Close() })
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: sessions}})
	opts.AsOf, opts.By = freeze, aggregate.ByDay
	zone := "Asia/Shanghai"
	opts.Timezone = &zone
	ctx := context.Background()
	summary, err := service.Summary(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Totals.Requests != 5 || summary.Totals.CostUSD.String() != "0.000973" || !summary.Totals.UnknownPricing ||
		summary.Totals.UnknownTokens.Input.String() != "85" || summary.Totals.UnknownTokens.Output.String() != "53" ||
		summary.Totals.UnknownTokens.CacheWrite.String() != "0" || summary.Totals.UnknownTokens.CacheRead.String() != "22" {
		t.Fatalf("partial grand total: %+v", summary.Totals)
	}
	for _, day := range []struct {
		key, cost string
		unknown   bool
	}{{"2026-07-17", "0.00095", false}, {"2026-07-18", "0.000023", true}} {
		found := false
		for _, row := range summary.Groups {
			if row.Key == day.key {
				found = true
				if row.CostUSD.String() != day.cost || row.UnknownPricing != day.unknown {
					t.Errorf("day %+v: %+v", day, row)
				}
			}
		}
		if !found {
			t.Fatalf("missing group %s", day.key)
		}
	}
	day := "2026-07-17"
	page, err := service.QueryEvents(ctx, summary.QueryID, query.EventFilter{Day: &day})
	if err != nil || page.Total != 1 || len(page.Rows) != 1 {
		t.Fatalf("day drill=%+v: %v", page, err)
	}
	row := page.Rows[0]
	if row.CostUSD == nil || row.CostUSD.String() != "0.00095" || row.CostBreakdown == nil ||
		!row.CostBreakdown.CachePriceZeroEstimated || row.CostBreakdown.Unknown.CacheWrite != 0 ||
		row.CostBreakdown.Unknown.CacheRead != 0 {
		t.Fatalf("day drill quote must distinguish estimated zero from unpriced tokens: %+v", row)
	}
}

// pricing_source_policy.rs::test_unknown_model_without_sources_is_unknown.
// With no price sources configured, even a known catalog model has no price.
func TestPortPricingOfflineSummaryLeavesUsageUnknown(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	sources, data := filepath.Join(root, "claude"), filepath.Join(root, "data")
	const entry = `{"type":"assistant","timestamp":"2026-08-01T10:00:00.000Z","sessionId":"c","message":{"id":"m","model":"claude-sonnet-4-5","usage":{"input_tokens":100,"output_tokens":10}}}`
	portWrite(t, filepath.Join(sources, "alpha", "s.jsonl"), entry)
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: sources}})
	opts.AsOf = time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	opts.By = aggregate.ByDay
	zone := "Asia/Shanghai"
	opts.Timezone = &zone
	service := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return opts.AsOf }})
	t.Cleanup(func() { _ = service.Close() })
	ctx := context.Background()
	summary, err := service.Summary(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	p := summary.Totals
	if p.Requests != 1 || !p.CostUSD.IsZero() || p.TotalCostUSD != nil || !p.UnknownPricing ||
		p.UnknownTokens.Input.String() != "100" || p.UnknownTokens.Output.String() != "10" {
		t.Fatalf("missing sources invented cost or swallowed unknown usage: %+v", p)
	}
	rows, err := service.QueryEvents(ctx, summary.QueryID, query.EventFilter{})
	if err != nil || len(rows.Rows) != 1 || rows.Rows[0].Model != "claude-sonnet-4-5" ||
		rows.Rows[0].CostUSD != nil || rows.Rows[0].CostBreakdown != nil {
		t.Fatalf("missing prices showed an estimate in details: %+v, %v", rows, err)
	}
}
