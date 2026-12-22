package integration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func portModelOptions(data string, plans []report.SourcePlan) report.SummaryOptions {
	opts := portReportOptions(data, plans)
	zone := "Asia/Shanghai"
	opts.Timezone = &zone
	opts.AsOf = time.Date(2026, 10, 8, 8, 0, 0, 0, time.UTC)
	return opts
}

func portModelService(t *testing.T, opts report.SummaryOptions) *report.Service {
	t.Helper()
	s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return opts.AsOf }})
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func portClaudeModelEvent(at time.Time, id, raw string) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":"%s","sessionId":"s1","cwd":"C:/work/alpha","message":{"id":"%s","model":"%s","usage":{"input_tokens":10,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`+"\n", at.UTC().Format(time.RFC3339Nano), id, raw)
}

// model_identity_contract.rs:1202. Same identity across two actual adapters
// changes only the model group, not original IDs or projects in the drill.
func TestPortModelIdentityGroupsAcrossAppsAndDrill(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	claude, codex, data := filepath.Join(root, "claude"), filepath.Join(root, "codex"), filepath.Join(root, "data")
	portWrite(t, filepath.Join(claude, "alpha", "one.jsonl"), portClaudeModelEvent(time.Date(2026, 10, 7, 5, 0, 0, 0, time.UTC), "a", "claude-opus-5-5"))
	portWrite(t, filepath.Join(codex, "sessions", "2026", "07", "17", "rollout-x.jsonl"), `{"timestamp":"2026-10-07T05:00:00.000Z","type":"session_meta","payload":{"id":"cx","session_id":"cx","cwd":"C:/work/beta"}}
{"timestamp":"2026-10-07T05:01:00.000Z","type":"turn_context","payload":{"turn_id":"t","model":"claude-opus-5.5","cwd":"C:/work/beta"}}
{"timestamp":"2026-10-07T05:02:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":20,"output_tokens":2,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":22}}}}
`)
	opts := portModelOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}, {Agent: model.Codex, Root: codex}})
	s := portModelService(t, opts)
	ctx := context.Background()
	r, err := s.Summary(ctx, opts)
	if err != nil || len(r.Groups) != 2 {
		t.Fatalf("cross-app summary=%+v, %v", r.Groups, err)
	}
	g := r.Groups[0]
	if g.Key != "anthropic/claudeopus55" || g.Requests != 2 || g.Tokens.Input.String() != "30" || g.Tokens.Output.String() != "3" {
		t.Fatalf("equivalent spellings were not one exact usage group: %+v", g)
	}
	limit := 50
	rows, err := s.QueryEvents(ctx, r.QueryID, query.EventFilter{Model: &g.Key, Limit: &limit})
	if err != nil || rows.Total != 2 || len(rows.Rows) != 2 {
		t.Fatalf("cross-app drill=%+v, %v", rows, err)
	}
	type identity struct {
		v            model.AgentKind
		raw, project string
	}
	got := []identity{
		{rows.Rows[0].Agent, rows.Rows[0].Model, rows.Rows[0].Project},
		{rows.Rows[1].Agent, rows.Rows[1].Model, rows.Rows[1].Project},
	}
	slices.SortFunc(got, func(a, b identity) int { return strings.Compare(string(a.v), string(b.v)) })
	want := []identity{{model.ClaudeCode, "claude-opus-5-5", "C:/work/alpha"}, {model.Codex, "claude-opus-5.5", "C:/work/beta"}}
	if !slices.Equal(got, want) {
		t.Fatalf("raw event identity = %+v, want %+v", got, want)
	}
}

// model_identity_contract.rs:963. Pin the original 200+10 boundary and
// exact decimal sum of all original, equivalently spelled request prices.
func TestPortModelIdentityDrillPagesKeepRawModelsAndCost(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	claude, data := filepath.Join(root, "claude"), filepath.Join(root, "data")
	const spellA, spellB = "claude-opus-5-5", "claude-opus-5.5"
	var fixture strings.Builder
	for i := 0; i < 210; i++ {
		stamp := time.Date(2026, 10, 7, 5, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second)
		raw := spellA
		if i%2 != 0 {
			raw = spellB
		}
		fixture.WriteString(portClaudeModelEvent(stamp, fmt.Sprintf("p-%d", i), raw))
	}
	portWrite(t, filepath.Join(claude, "alpha", "all.jsonl"), fixture.String())
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	md := filepath.Join(data, "pricing-modelsdev.json")
	if _, err := modelsdev.SyncWithBody(md, []byte(`{"acme":{"models":{"claude-opus-5.5":{"name":"Claude Opus 5.5","cost":{"input":3,"output":15}}}}}`), "2026-10-07T08:00:00Z"); err != nil {
		t.Fatal(err)
	}
	opts := portModelOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}})
	s := portModelService(t, opts)
	ctx := context.Background()
	r, err := s.Summary(ctx, opts)
	if err != nil || len(r.Groups) != 2 {
		t.Fatalf("summary=%+v, %v", r.Groups, err)
	}
	group := r.Groups[0]
	if group.Key != "anthropic/claudeopus55" || group.Label == nil || *group.Label != "Claude Opus 5.5" ||
		group.Requests != 210 || group.CostUSD.String() != "0.00945" {
		t.Fatalf("trusted label and exact grouped cost: %+v", group)
	}
	limit := 200
	filter := query.EventFilter{Model: &group.Key, Limit: &limit}
	before := map[string]bool{}
	rawSeen := map[string]bool{}
	var money decimal.Decimal
	for _, want := range []int{200, 10} {
		page, err := s.QueryEvents(ctx, r.QueryID, filter)
		if err != nil || page.Total != 210 || len(page.Rows) != want {
			t.Fatalf("page total=%d actual=%d want page=%d: %v", page.Total, len(page.Rows), want, err)
		}
		for _, row := range page.Rows {
			if before[row.RecordID] || row.Project != "C:/work/alpha" || row.CostUSD == nil || row.CostUSD.String() != "0.000045" {
				t.Fatalf("wrong raw drill row: %+v", row)
			}
			before[row.RecordID], rawSeen[row.Model] = true, true
			money, err = money.CheckedAdd(*row.CostUSD)
			if err != nil {
				t.Fatal(err)
			}
		}
		cursor := page.Rows[len(page.Rows)-1].Cursor
		filter.Before = &cursor
	}
	if len(before) != 210 || len(rawSeen) != 2 || !rawSeen[spellA] || !rawSeen[spellB] || money.Cmp(group.CostUSD) != 0 {
		t.Fatalf("paged raw spellings/cost=%+v / %s; requests=%d group=%+v", rawSeen, money, len(before), group)
	}
}

// model_identity_contract.rs:787,914. Every model event is priced separately,
// even when its group totals cross a segment threshold or several time ranges.
func TestPortModelIdentityPerRequestPricingSumsBeforeGrouping(t *testing.T) {
	type event struct {
		clock, raw string
		input      uint64
		cost       string
	}
	const base, alternate = "claude-opus-5-5", "claude-opus-5.5"
	for _, tc := range []struct {
		label, priceFile, priceBody, cost string
		events                            []event
	}{
		{"threshold_applies_per_request", "pricing-modelsdev.json", `{"v":4,"synced_at":"t","entries":[{"id":"acme/claude-opus-5.5","name":"Opus 5.5","input":4.0,"output":20.0,"segments":[{"min_tokens":272001,"input":8.0,"output":40.0}]}]}`, "1.2", []event{{"05:00", base, 200_000, "0.8"}, {"06:00", alternate, 100_000, "0.4"}}},
		{"timestamp_applies_per_request", "pricing.toml", "[[model]]\nprefix='claude-opus-5-5'\ninput=2.0\n[[model.schedule]]\nlabel='peak'\ntimezone='UTC'\n[[model.schedule.period]]\nstart_time='09:00'\nend_time='18:00'\ninput=6.0\n", "8", []event{{"10:00", base, 1_000_000, "6"}, {"02:00", base, 1_000_000, "2"}}},
		{"raw_aliases_have_individual_line_totals", "pricing-modelsdev.json", `{"v":4,"synced_at":"t","entries":[{"id":"acme/claude-opus-5.5","name":"Opus 5.5","input":3.0,"output":15.0}]}`, "9", []event{{"05:00", base, 1_000_000, "3"}, {"06:00", alternate, 2_000_000, "6"}}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			claude, data := filepath.Join(root, "claude"), filepath.Join(root, "data")
			var b strings.Builder
			exact := map[string]event{}
			for i, e := range tc.events {
				id := fmt.Sprintf("m-%d", i)
				exact[id] = e
				b.WriteString(portClaudeModelWithUsage("2026-10-07T"+e.clock+":00Z", id, e.raw, e.input, 0))
			}
			portWrite(t, filepath.Join(claude, "alpha", "s.jsonl"), b.String())
			portWrite(t, filepath.Join(data, tc.priceFile), tc.priceBody)
			opts := portModelOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}})
			ctx := context.Background()
			s := portModelService(t, opts)
			summary, err := s.Summary(ctx, opts)
			if err != nil || len(summary.Groups) != 2 {
				t.Fatalf("usage groups %+v,%v", summary.Groups, err)
			}
			group := summary.Groups[0]
			if group.Key != "anthropic/claudeopus55" || group.Requests != 2 || group.CostUSD.String() != tc.cost ||
				summary.Totals.CostUSD.Cmp(group.CostUSD) != 0 {
				t.Fatalf("per-request pricing was replaced by pricing merged usage: %+v", group)
			}
			drill, err := s.QueryEvents(ctx, summary.QueryID, query.EventFilter{Model: &group.Key})
			if err != nil || drill.Total != 2 || len(drill.Rows) != 2 {
				t.Fatalf("usage drill=%+v,%v", drill, err)
			}
			var sum decimal.Decimal
			for _, row := range drill.Rows {
				e, known := exact[row.RecordID]
				if !known || row.Model != e.raw || row.CostUSD == nil || row.CostUSD.String() != e.cost {
					t.Fatalf("per-request quote changed for %s: %+v / %+v", row.RecordID, row, e)
				}
				delete(exact, row.RecordID)
				sum, err = sum.CheckedAdd(*row.CostUSD)
				if err != nil {
					t.Fatal(err)
				}
			}
			if len(exact) != 0 || sum.Cmp(group.CostUSD) != 0 {
				t.Fatalf("sum of drill prices %s vs %s, missing=%v", sum, group.CostUSD, exact)
			}
		})
	}
}

// model_identity_contract.rs:134,765,866,880. The group key is structural,
// while its visible label falls back to one deterministic original spelling.
func TestPortModelIdentityGroupUsageVersionsAndFallbackNames(t *testing.T) {
	for _, tc := range []struct {
		name, modelsDev, firstLabel string
		raw, keys                   []string
		n                           uint64
	}{
		{"trusted_label_is_not_namespace_claim", `{"v":4,"synced_at":"t","entries":[{"id":"acme/claude-opus-5.5","name":"Claude Opus 5.5","input":3.0,"output":15.0}]}`, "Claude Opus 5.5", []string{"claude-opus-5-5", "claude-opus-5.5", "CLAUDE_OPUS_5_5"}, []string{"anthropic/claudeopus55", "合计"}, 10},
		{"missing_label_uses_original_representative", "", "unnamed-alpha-1", []string{"unnamed-alpha-1", "unnamed-alpha.1"}, []string{"unnamedalpha1", "合计"}, 10},
		{"blank_label_uses_original_representative", `{"v":4,"synced_at":"t","entries":[{"id":"acme/opus-5.5","name":"   ","input":3.0,"output":15.0}]}`, "opus-5.5", []string{"opus-5.5"}, []string{"opus55", "合计"}, 10},
		{"equivalent_spelling_conserves_usage", "", "Claude Opus 5.5", []string{"claude-opus-5-5", "claude-opus-5.5", "claude-opus-5-5"}, []string{"anthropic/claudeopus55", "合计"}, 100},
		{"distinct_date_version_variant_and_generation", "", "Claude Opus 5.5", []string{"claude-opus-5-5", "claude-opus-5-5-20260101", "claude-opus-5-5:free", "claude-opus-5-6"}, []string{"anthropic/claudeopus55", "claudeopus5520260101", "claudeopus55:free", "claudeopus56", "合计"}, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			claude, data := filepath.Join(root, "claude"), filepath.Join(root, "data")
			var b strings.Builder
			for i, raw := range tc.raw {
				b.WriteString(portClaudeModelWithUsage(fmt.Sprintf("2026-10-07T05:00:%02dZ", i), fmt.Sprintf("m-%d", i), raw, tc.n, 1))
			}
			portWrite(t, filepath.Join(claude, "alpha", "s.jsonl"), b.String())
			if tc.modelsDev != "" {
				portWrite(t, filepath.Join(data, "pricing-modelsdev.json"), tc.modelsDev)
			}
			opts := portModelOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}})
			s := portModelService(t, opts)
			summary, err := s.Summary(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			wantRequests := uint64(len(tc.raw))
			gotKeys := make([]string, len(summary.Groups))
			for i, g := range summary.Groups {
				gotKeys[i] = g.Key
			}
			if !slices.Equal(gotKeys, tc.keys) || summary.Totals.Requests != wantRequests ||
				summary.Totals.Tokens.Input.String() != fmt.Sprint(tc.n*wantRequests) ||
				summary.Totals.Tokens.Output.String() != fmt.Sprint(wantRequests) {
				t.Fatalf("model grouping changed group identities or totals: %+v", summary.Groups)
			}
			first := summary.Groups[0]
			if first.Label == nil || *first.Label != tc.firstLabel {
				t.Fatalf("first group display label not %q: %+v", tc.firstLabel, first)
			}
			perGroup := uint64(1)
			if len(tc.keys) == 2 {
				perGroup = wantRequests
			}
			for _, g := range summary.Groups[:len(summary.Groups)-1] {
				if g.Requests != perGroup || g.Tokens.Input.String() != fmt.Sprint(tc.n*perGroup) ||
					g.Tokens.Output.String() != fmt.Sprint(perGroup) || !g.Tokens.CacheRead.IsZero() || !g.Tokens.CacheWrite.IsZero() {
					t.Fatalf("group counters do not conserve all four buckets: %+v", g)
				}
			}
		})
	}
}

func portClaudeModelWithUsage(stamp, id, raw string, input, output uint64) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":"s1","cwd":"C:/work/alpha","message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"output_tokens":%d,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`+"\n", stamp, id, raw, input, output)
}
