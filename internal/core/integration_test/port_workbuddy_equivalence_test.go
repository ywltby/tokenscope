package integration_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// workbuddy_existing_equivalence.rs freezes pre-WorkBuddy behavior for Claude
// and Codex, including weak compaction, model changes and all four token bins.
func TestPortFrozenWorkBuddyPreexistingPipeline(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	data, claude, codex := filepath.Join(root, "data"), filepath.Join(root, "claude"), filepath.Join(root, "codex")
	portWrite(t, filepath.Join(claude, "alpha", "sess-wb01.jsonl"), `{"type":"assistant","timestamp":"2026-08-01T10:00:00.000Z","sessionId":"g1","message":{"id":"m1","model":"claude-sonnet-4-5","usage":{"input_tokens":1000,"output_tokens":200,"cache_creation_input_tokens":3000,"cache_read_input_tokens":5000}}}
{"type":"assistant","timestamp":"2026-08-01T11:00:00.000Z","sessionId":"g1","message":{"id":"m2","model":"unknown-model-x","usage":{"input_tokens":100,"output_tokens":50,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}
{"type":"assistant","timestamp":"2026-08-01T10:30:00.000Z","sessionId":"g1","message":{"id":"m1","model":"claude-sonnet-4-5","usage":{"input_tokens":1500,"output_tokens":250,"cache_creation_input_tokens":3000,"cache_read_input_tokens":5000}}}
`)
	portWrite(t, filepath.Join(codex, "2026", "08", "01", "rollout-wb01.jsonl"), `{"timestamp":"2026-08-01T11:59:00.000Z","type":"session_meta","payload":{"id":"g2","session_id":"g2","cwd":"C:/work/beta"}}
{"timestamp":"2026-08-01T11:59:30.000Z","type":"turn_context","payload":{"turn_id":"t","model":"model-a","cwd":"C:/work/beta"}}
{"timestamp":"2026-08-01T12:00:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":15000,"output_tokens":100,"cached_input_tokens":12000,"cache_write_input_tokens":3000,"reasoning_output_tokens":0,"total_tokens":15100}}}}
{"timestamp":"2026-08-01T12:05:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":5,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":15}}}}
{"timestamp":"2026-08-01T12:06:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":5,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":15}}}}
{"timestamp":"2026-08-01T12:08:00.000Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"model-b"}}}
{"timestamp":"2026-08-01T12:10:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":50,"output_tokens":20,"cached_input_tokens":10,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":70}}}}
{"timestamp":"2026-08-01T12:20:00.000Z","type":"token_usage_record","payload":{"response_id":"synthetic-response-wb01","usage":{"input_tokens":26705,"output_tokens":491,"cached_input_tokens":12000,"cache_write_input_tokens":3000,"total_tokens":27196}}}
{"timestamp":"2026-08-01T12:25:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":0,"output_tokens":0,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":99999}}}}
{"timestamp":"2026-08-01T12:26:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":0,"output_tokens":0,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":99999}}}}
{"timestamp":"2026-08-02T09:00:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":50,"cached_input_tokens":20,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":150}}}}
`)
	portWrite(t, filepath.Join(data, "pricing.toml"), `[[model]]
prefix = "claude-sonnet-4-5"
input = 3.0
output = 15.0
cache_write = 3.75
cache_read = 0.3
[[model]]
prefix = "model-a"
input = 4.0
output = 20.0
cache_write = 5.0
cache_read = 0.4
[[model]]
prefix = "model-b"
input = 2.0
output = 10.0
cache_write = 2.5
cache_read = 0.2
`)
	at := time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)
	s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return at }})
	defer s.Close()
	tz := "Asia/Shanghai"
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}, {Agent: model.Codex, Root: codex}})
	opts.AsOf = at
	opts.By = aggregate.ByDay
	opts.Timezone = &tz
	byDay, err := s.Summary(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	x := byDay.Totals
	if x.Requests != 7 || x.CostUSD.String() != "0.082106" ||
		!x.UnknownPricing || x.UnknownTokens.Input.String() != "100" || x.UnknownTokens.Output.String() != "50" {
		t.Fatalf("independent totals: %+v", x)
	}
	portAssertBuckets(t, x.Tokens, model.TokenCounts{Input: 13435, Output: 966, CacheWrite: 9000, CacheRead: 29030})
	if len(byDay.Groups) != 3 || byDay.Groups[0].Key != "2026-08-01" || byDay.Groups[0].Requests != 6 || byDay.Groups[0].CostUSD.String() != "0.081442" ||
		byDay.Groups[1].Key != "2026-08-02" || byDay.Groups[1].Requests != 1 || byDay.Groups[1].CostUSD.String() != "0.000664" {
		t.Fatalf("days %+v", byDay.Groups)
	}
	for _, src := range byDay.Sources {
		if src.Agent == model.Codex && (src.Stats.DuplicatesDropped != 1 || src.Stats.SkippedZeroUsage != 1 || src.Stats.Events != 5 || src.Stats.BadLines != 0) {
			t.Fatalf("cold Codex %+v", src.Stats)
		}
	}
	for _, p := range []struct {
		by    aggregate.GroupBy
		keys  []string
		calls []uint64
	}{
		{aggregate.ByModel, []string{"anthropic/claudesonnet45", "modela", "modelb", "unknownmodelx", "合计"}, []uint64{1, 2, 3, 1, 7}},
		{aggregate.ByAgent, []string{"claude-code", "codex", "合计"}, []uint64{2, 5, 7}},
		{aggregate.ByProject, []string{"C:/work/beta", "alpha", "合计"}, []uint64{5, 2, 7}},
	} {
		input := opts
		input.By = p.by
		got, err := s.Summary(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		var labels []string
		var calls []uint64
		for _, g := range got.Groups {
			labels = append(labels, g.Key)
			calls = append(calls, g.Requests)
		}
		if !slices.Equal(labels, p.keys) || !slices.Equal(calls, p.calls) {
			t.Fatalf("%s labels %v counts %v", p.by, labels, calls)
		}
	}
	only := opts
	app := model.Codex
	only.Agent = &app
	if got, err := s.Summary(ctx, only); err != nil || got.Totals.Requests != 5 {
		t.Fatalf("Codex slice %+v %v", got.Totals, err)
	}
	handle, err := s.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release(handle.QueryID)
	e, err := s.QueryEvents(ctx, handle.QueryID, query.EventFilter{})
	if err != nil || e.Total != 7 || len(e.Rows) != 7 {
		t.Fatalf("event snapshot %+v %v", e, err)
	}
	// The pinned baseline snapshots the stored event timestamp, not the
	// localized minute/second shown by the details table.
	db, err := history.OpenWithClock(ctx, filepath.Join(data, "history.db"), func() time.Time { return at })
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	read, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	txt := func(v *string, fallback string) string {
		if v == nil {
			return fallback
		}
		return *v
	}
	var rows []string
	if err := read.ForEachRowBatchWindow(ctx, history.RowWindow{}, 2, func(events []history.Row) error {
		for _, r := range events {
			ts := time.Unix(r.TsSeconds, r.TsNanos).UTC().Format(time.RFC3339Nano)
			rows = append(rows, fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%s/%s/%s/%s", r.App, ts, r.ModelRaw,
				txt(r.SessionID, ""), txt(r.ProjectKey, ""), txt(r.RecordID, ""), txt(r.EventCwd, "-"), r.InputTokens, r.OutputTokens, r.CacheWriteTokens, r.CacheReadTokens))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(rows)
	want := `claude-code|2026-08-01T10:30:00Z|claude-sonnet-4-5|g1|alpha|m1|-|1500/250/3000/5000
claude-code|2026-08-01T11:00:00Z|unknown-model-x|g1|alpha|m2|-|100/50/0/0
codex|2026-08-01T12:00:00Z|model-a|g2|C:/work/beta||C:/work/beta|0/100/3000/12000
codex|2026-08-01T12:05:00Z|model-a|g2|C:/work/beta||C:/work/beta|10/5/0/0
codex|2026-08-01T12:10:00Z|model-b|g2|C:/work/beta||C:/work/beta|40/20/0/10
codex|2026-08-01T12:20:00Z|model-b|g2|C:/work/beta||C:/work/beta|11705/491/3000/12000
codex|2026-08-02T09:00:00Z|model-b|g2|C:/work/beta||C:/work/beta|80/50/0/20`
	if strings.Join(rows, "\n") != want {
		t.Fatalf("stored event snapshot\n%s", strings.Join(rows, "\n"))
	}
	normalize := func(r report.SummaryReport) report.SummaryReport {
		r.QueryID, r.GeneratedAt = "", ""
		for i := range r.Sources {
			r.Sources[i].Stats.DuplicatesDropped = 0
		}
		return r
	}
	warm, err := s.Summary(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Refresh = true
	rebuild, err := s.Summary(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(normalize(byDay), normalize(warm)) || !reflect.DeepEqual(normalize(byDay), normalize(rebuild)) {
		t.Fatal("frozen report diverged between cold, cached and refresh views")
	}
}

func TestPortFrozenWorkBuddyExistingSettingsRoundTrip(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	claude, codex := settings.DefaultSourceConfig(), settings.DefaultSourceConfig()
	claude.AutoDiscover = false
	claude.ExcludedAutoPaths = []string{"D:/logs/claude/projects"}
	claude.AdditionalPaths = []settings.AdditionalSourcePath{{Path: "D:/history/claude/projects", Enabled: false}}
	codex.Enabled = false
	want := settings.Default()
	want.Sources.Claude, want.Sources.Codex = &claude, &codex
	if err := settings.Update(path, func(s *settings.Settings) error { *s = want; return nil }); err != nil {
		t.Fatal(err)
	}
	a, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r, err := settings.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a1, a2 := r.SourceConfig(model.ClaudeCode), r.SourceConfig(model.Codex)
	if !a1.Enabled || a1.AutoDiscover || !slices.Equal(a1.ExcludedAutoPaths, claude.ExcludedAutoPaths) ||
		!slices.Equal(a1.AdditionalPaths, claude.AdditionalPaths) || a2.Enabled || !a2.AutoDiscover || len(a2.AdditionalPaths) != 0 {
		t.Fatalf("stored app configs %+v %+v", a1, a2)
	}
	if !settings.Default().SourceConfig(model.ClaudeCode).Enabled || !settings.Default().SourceConfig(model.Codex).Enabled {
		t.Fatal("unconfigured baseline disabled")
	}
	if !bytes.Contains(a, []byte("[sources.claude]")) || !bytes.Contains(a, []byte("[sources.codex]")) {
		t.Fatal("stored source keys changed")
	}
	if err = settings.Update(path, func(s *settings.Settings) error { *s = r; return nil }); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(a, b) {
		t.Fatalf("TOML disk roundtrip changed bytes: %v", err)
	}
}
