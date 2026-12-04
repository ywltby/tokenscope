package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// partial_pricing.rs: use the same independent token/cost arithmetic from a
// generated Codex source, with no dependency on the retired Rust crate.
func TestPortPartialPricingAndRequestDetailAgree(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data, source := filepath.Join(root, "owned"), filepath.Join(root, "codex")
	rows := []struct {
		id, model, ts        string
		in, out, write, read uint64
	}{
		{"j17-priced", "gpt-5.6-sol", "2026-07-17T15:59:00Z", 1000, 100, 50, 200},
		{"j18-priced-first", "gpt-5.6-sol", "2026-07-17T16:01:00Z", 10, 5, 0, 0},
		{"j18-priced-second", "gpt-5.6-sol", "2026-07-17T16:02:01Z", 1, 1, 0, 0},
		{"j18-unknown-first", "gpt-5.5", "2026-07-18T02:02:00Z", 100, 50, 0, 20},
		{"j18-unknown-second", "gpt-5.4", "2026-07-17T16:06:00Z", 7, 3, 0, 2},
	}
	project := filepath.ToSlash(filepath.Join(root, "source-project"))
	for _, r := range rows {
		portWrite(t, filepath.Join(source, "2026", "07", "rollout-"+r.id+".jsonl"),
			portCodexFixture(r.id, r.model, r.ts, project, r.in, r.out, r.write, r.read))
	}
	zone := "Asia/Shanghai"
	portWrite(t, filepath.Join(data, "pricing-modelsdev.json"), `{"v":2,"synced_at":"t","entries":[{"id":"gpt-5.6-sol","name":null,"input":1.0,"output":2.0}]}`)
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: source}})
	opts.By, opts.Timezone = aggregate.ByDay, &zone
	onlyCodex := model.Codex
	opts.Agent = &onlyCodex
	ctx := context.Background()
	s := portService(t)
	got, err := s.Summary(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	days := map[string]aggregate.Group{}
	for _, group := range got.Groups {
		days[group.Key] = group
	}
	first, second := days["2026-07-17"], days["2026-07-18"]
	if first.CostUSD.String() != "0.00095" || first.UnknownPricing || !first.CachePriceZeroEstimated ||
		second.CostUSD.String() != "0.000023" || !second.UnknownPricing || got.Totals.CostUSD.String() != "0.000973" ||
		!got.Totals.UnknownPricing || got.Totals.Requests != 5 {
		t.Fatalf("partial cost: d1=%+v d2=%+v total=%+v", first, second, got.Totals)
	}
	portAssertBuckets(t, first.UnknownTokens, model.TokenCounts{})
	missing := model.TokenCounts{Input: 85, Output: 53, CacheRead: 22}
	portAssertBuckets(t, second.UnknownTokens, missing)
	portAssertBuckets(t, got.Totals.UnknownTokens, missing)
	events, err := s.QueryEvents(ctx, got.QueryID, query.EventFilter{})
	if err != nil || events.Total != 5 || len(events.Rows) != 5 {
		t.Fatalf("events=%+v err=%v", events, err)
	}
	hit := 0
	for _, row := range events.Rows {
		if strings.HasPrefix(row.TS, "2026-07-17") {
			hit++
			if row.CostUSD == nil || row.CostUSD.String() != "0.00095" || row.CostBreakdown == nil || !row.CostBreakdown.CachePriceZeroEstimated {
				t.Fatalf("summary/row estimates diverged: %+v", row)
			}
		}
	}
	if hit != 1 {
		t.Fatalf("wanted one priced day-one row, got %d", hit)
	}
}

func portService(t *testing.T) *report.Service {
	t.Helper()
	s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return portFrozenClock }})
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func portCodexFixture(id, modelName, stamp, project string, input, output, write, read uint64) string {
	return fmt.Sprintf("{\"timestamp\":%q,\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"session_id\":%q,\"cwd\":%q}}\n"+
		"{\"timestamp\":%q,\"type\":\"turn_context\",\"payload\":{\"model\":%q,\"cwd\":%q}}\n"+
		"{\"timestamp\":%q,\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"last_token_usage\":{\"input_tokens\":%d,\"output_tokens\":%d,\"cache_write_input_tokens\":%d,\"cached_input_tokens\":%d,\"total_tokens\":%d}}}}\n",
		stamp, id, id, project, stamp, modelName, project, stamp, input, output, write, read, input+output)
}

func TestPortSourceTokenBucketsConserveAndKeepUint64Max(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data, claude, codex := filepath.Join(root, "owned"), filepath.Join(root, "claude"), filepath.Join(root, "codex")
	project := filepath.ToSlash(filepath.Join(root, "project"))
	body := fmt.Sprintf("{\"type\":\"assistant\",\"timestamp\":\"2026-07-17T15:00:00Z\",\"sessionId\":\"c\",\"cwd\":%q,\"message\":{\"id\":\"request\",\"model\":\"unknown-claude-model\",\"usage\":{\"input_tokens\":10,\"output_tokens\":11,\"cache_creation_input_tokens\":12,\"cache_read_input_tokens\":13}}}\n", project)
	portWrite(t, filepath.Join(claude, "projects", "sample.jsonl"), body)
	portWrite(t, filepath.Join(codex, "2026", "07", "rollout-four.jsonl"), portCodexFixture("four", "unknown-codex-model", "2026-07-17T15:00:00Z", project, 1000, 100, 50, 200))
	portWrite(t, filepath.Join(codex, "2026", "07", "rollout-max.jsonl"), portCodexFixture("max", "unknown-codex-model", "2026-07-17T15:02:00Z", project, math.MaxUint64, 0, 0, 0))
	ctx := context.Background()
	s := portService(t)
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}, {Agent: model.Codex, Root: codex}})
	h, err := s.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	list, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{})
	if err != nil || list.Total != 3 || len(list.Rows) != 3 {
		t.Fatalf("events=%+v %v", list, err)
	}
	var matchFour, matchMax, matchClaude bool
	for _, row := range list.Rows {
		switch {
		case row.Agent == model.ClaudeCode:
			matchClaude = row.Input.String() == "10" && row.Output.String() == "11" && row.CacheWrite.String() == "12" && row.CacheRead.String() == "13"
		case row.Input.String() == "18446744073709551615":
			matchMax = row.Output.IsZero() && row.CacheWrite.IsZero() && row.CacheRead.IsZero()
		default:
			matchFour = row.Input.String() == "750" && row.Output.String() == "100" && row.CacheWrite.String() == "50" && row.CacheRead.String() == "200"
		}
	}
	if !matchFour || !matchMax || !matchClaude {
		t.Fatalf("buckets changed: %+v", list.Rows)
	}
}

// query_time_range.rs: freeze one explicit as-of and assert civil and instant
// boundaries, rollup participation, and the same wire range in both views.
func TestPortQueryFrozenTimeBoundsAllFourModes(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data, native := filepath.Join(root, "owned"), filepath.Join(root, "claude")
	portWrite(t, filepath.Join(native, "project", "log.jsonl"),
		portClaudeAt("old", "2026-07-17T11:59:59Z", 1, root)+
			portClaudeAt("edge", "2026-07-17T12:00:00Z", 10, root)+
			portClaudeAt("near", "2026-07-18T11:59:59Z", 100, root)+
			portClaudeAt("asof", "2026-07-18T12:00:00Z", 1000, root)+
			portClaudeAt("later", "2026-07-18T12:01:00Z", 10000, root))
	ctx := context.Background()
	db, err := history.Open(ctx, filepath.Join(data, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	roll := history.DailyRollupWrite{LogicalSource: "synthetic", Day: "2026-07-17", SourceTZ: "UTC", App: model.ClaudeCode, ProviderID: "local", Model: "frozen-rollup-model",
		RequestCount: 5, Tokens: model.TokenCounts{Input: 200}, InputSemantics: 2}
	_, err = db.ApplyRollupImport(ctx, []history.DailyRollupWrite{roll}, history.KeepExisting, history.ImportRunRecord{
		LogicalSource: "synthetic", SourcePath: "fixture", SourceSchema: "synthetic", StartedUTC: "2026-07-18T00:00:00Z", Status: "committed", ImportRevision: 2}, nil)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := portService(t)
	base := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: native}})
	base.AsOf = time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	base.By = aggregate.ByDay
	hours, one := uint32(24), uint32(1)
	d17, d18 := "2026-07-17", "2026-07-18"
	startDay, endDay := "2026-07-17T00:00", "2026-07-17T23:59"
	hitStart, hitEnd := "2026-07-17T10:00", "2026-07-17T10:15"
	missStart, missEnd := "2026-07-18T11:50", "2026-07-18T11:59"
	var date, custom report.SummaryReport
	for _, c := range []struct {
		name             string
		rng              timeutil.QueryRangeOptions
		req              uint64
		input, rangeJSON string
		rollups          uint64
		exclusion        bool
	}{
		{"all", timeutil.QueryRangeOptions{}, 10, "11311", "null", 1, false},
		{"days", timeutil.QueryRangeOptions{Days: &one}, 2, "1100", `{"granularity":"day","from":"2026-07-18","to":"2026-07-18"}`, 0, false},
		{"date", timeutil.QueryRangeOptions{From: &d17, To: &d17}, 7, "211", `{"granularity":"day","from":"2026-07-17","to":"2026-07-17"}`, 1, false},
		{"custom day", timeutil.QueryRangeOptions{StartAt: &startDay, EndAt: &endDay}, 7, "211", `{"granularity":"day","from":"2026-07-17","to":"2026-07-17"}`, 1, false},
		{"until now", timeutil.QueryRangeOptions{StartAt: &startDay, UntilNow: true}, 9, "1311", `{"granularity":"day","from":"2026-07-17","to":"2026-07-18"}`, 1, false},
		{"24h", timeutil.QueryRangeOptions{RollingHours: &hours}, 3, "1110", `{"granularity":"instant","start_local":"2026-07-17T12:00","end_local":"2026-07-18T12:00","start":"2026-07-17T12:00:00Z","end":"2026-07-18T12:00:00Z"}`, 0, true},
		{"instant hit", timeutil.QueryRangeOptions{StartAt: &hitStart, EndAt: &hitEnd}, 0, "0", `{"granularity":"instant","start_local":"2026-07-17T10:00","end_local":"2026-07-17T10:15","start":"2026-07-17T10:00:00Z","end":"2026-07-17T10:15:00Z"}`, 0, true},
		{"instant miss", timeutil.QueryRangeOptions{StartAt: &missStart, EndAt: &missEnd}, 1, "100", `{"granularity":"instant","start_local":"2026-07-18T11:50","end_local":"2026-07-18T11:59","start":"2026-07-18T11:50:00Z","end":"2026-07-18T11:59:00Z"}`, 0, false},
		{"instant span", timeutil.QueryRangeOptions{StartAt: &hitStart, EndAt: &missEnd}, 3, "111", `{"granularity":"instant","start_local":"2026-07-17T10:00","end_local":"2026-07-18T11:59","start":"2026-07-17T10:00:00Z","end":"2026-07-18T11:59:00Z"}`, 0, true},
		{"one sided", timeutil.QueryRangeOptions{To: &d18}, 9, "1311", `{"granularity":"day","from":null,"to":"2026-07-18"}`, 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			opts := base
			opts.Range = c.rng
			h, err := s.QueryBegin(ctx, opts, true)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Release(h.QueryID)
			got, err := s.QuerySummary(ctx, h.QueryID)
			if err != nil || got.Totals.Requests != c.req || got.Totals.Tokens.Input.String() != c.input ||
				got.RollupCoverage.RollupBuckets != c.rollups || got.RollupCoverage.RollupsExcludedForInstantRange != c.exclusion {
				t.Fatalf("query totals=%+v coverage=%+v err=%v", got.Totals, got.RollupCoverage, err)
			}
			var sum uint64
			for _, group := range got.Groups {
				if group.Key != got.Totals.Key {
					sum += group.Requests
				}
			}
			if sum != c.req {
				t.Fatalf("day groups total=%d want=%d", sum, c.req)
			}
			for _, v := range []any{h, got} {
				b, err := json.Marshal(v)
				var doc map[string]json.RawMessage
				if err == nil {
					err = json.Unmarshal(b, &doc)
				}
				if err != nil || string(doc["range"]) != c.rangeJSON {
					t.Fatalf("range wire=%s want=%s err=%v", doc["range"], c.rangeJSON, err)
				}
			}
			if c.name == "date" {
				date = got
			}
			if c.name == "custom day" {
				custom = got
			}
		})
	}
	if !reflect.DeepEqual(date.Totals, custom.Totals) || !reflect.DeepEqual(date.Groups, custom.Groups) ||
		!reflect.DeepEqual(date.RollupCoverage, custom.RollupCoverage) {
		t.Fatalf("day-aligned custom range differs from equivalent civil dates: %+v / %+v", date, custom)
	}
}
func portClaudeAt(id, ts string, input int, project string) string {
	return strings.Replace(portClaudeLine(id, input, project), "2026-07-11T15:00:00Z", ts, 1)
}
