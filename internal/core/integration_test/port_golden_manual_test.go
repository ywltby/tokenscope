package integration_test

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// golden_reconciliation.rs. Fixed hand-derived amounts verify the
// product pipeline independently of the serialized dual-engine comparison.
func TestPortGoldenHandComputedReconciliation(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	cc, cx, data := filepath.Join(root, "claude"), filepath.Join(root, "codex"), filepath.Join(root, "owned")
	portWrite(t, filepath.Join(cc, "alpha", "session-g1.jsonl"), `{"type":"assistant","timestamp":"2026-08-01T10:00:00.000Z","sessionId":"g1","message":{"id":"m1","model":"claude-sonnet-4-5","usage":{"input_tokens":1000,"output_tokens":200,"cache_creation_input_tokens":3000,"cache_read_input_tokens":5000}}}
{"type":"assistant","timestamp":"2026-08-01T11:00:00.000Z","sessionId":"g1","message":{"id":"m2","model":"unknown-model-x","usage":{"input_tokens":100,"output_tokens":50,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}
{"type":"assistant","timestamp":"2026-08-01T10:30:00.000Z","sessionId":"g1","message":{"id":"m1","model":"claude-sonnet-4-5","usage":{"input_tokens":1500,"output_tokens":250,"cache_creation_input_tokens":3000,"cache_read_input_tokens":5000}}}
`)
	portWrite(t, filepath.Join(cx, "2026", "08", "01", "rollout-synthetic.jsonl"), `{"timestamp":"2026-08-01T11:59:00.000Z","type":"session_meta","payload":{"id":"g2","session_id":"g2","cwd":"C:/work/beta"}}
{"timestamp":"2026-08-01T11:59:30.000Z","type":"turn_context","payload":{"model":"gpt-5.6-sol","cwd":"C:/work/beta"}}
{"timestamp":"2026-08-01T12:00:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":15000,"output_tokens":100,"cached_input_tokens":12000,"cache_write_input_tokens":3000,"reasoning_output_tokens":0,"total_tokens":15100}}}}
{"timestamp":"2026-08-01T12:05:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":5,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":15}}}}
{"timestamp":"2026-08-01T12:06:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":5,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":15}}}}
{"timestamp":"2026-08-02T09:00:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":50,"cached_input_tokens":20,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":150}}}}
`)
	portWrite(t, filepath.Join(data, "pricing.toml"), portClaudeTariff+portCodexTariffs)
	now := time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)
	o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: cc}, {Agent: model.Codex, Root: cx}})
	z := "Asia/Shanghai"
	o.Timezone, o.AsOf, o.By = &z, now, aggregate.ByDay
	s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return now }})
	defer s.Close()
	cold := portPinnedGroupView(t, s, o, aggregate.ByDay)
	all := cold.Totals
	if all.Requests != 5 || all.CostUSD.String() != "0.044268" || !all.UnknownPricing {
		t.Fatalf("hand-computed total %+v", all)
	}
	portAssertBuckets(t, all.Tokens, model.TokenCounts{Input: 1690, Output: 455, CacheWrite: 6000, CacheRead: 17020})
	portAssertBuckets(t, all.UnknownTokens, model.TokenCounts{Input: 100, Output: 50})
	if len(cold.Groups) != 3 || cold.Groups[0].Key != "2026-08-01" || cold.Groups[0].Requests != 4 || cold.Groups[0].CostUSD.String() != "0.04294" ||
		cold.Groups[1].Key != "2026-08-02" || cold.Groups[1].Requests != 1 || cold.Groups[1].CostUSD.String() != "0.001328" {
		t.Fatalf("hand-computed days %+v", cold.Groups)
	}
	m := portPinnedGroupView(t, s, o, aggregate.ByModel)
	keys, labels := portLabels(m.Groups)
	if !slices.Equal(keys, []string{"anthropic/claudesonnet45", "openai/gpt56sol", "unknownmodelx", "合计"}) ||
		!slices.Equal(labels, []string{"Claude Sonnet 4.5 (latest)", "GPT-5.6 Sol", "unknown-model-x", ""}) {
		t.Fatalf("hand-computed model keys/labels %v %v", keys, labels)
	}
	p := portPinnedGroupView(t, s, o, aggregate.ByProject)
	keys, labels = portLabels(p.Groups)
	if !slices.Equal(keys, []string{"C:/work/beta", "alpha", "合计"}) || labels[0] != "beta" || p.Groups[0].Requests != 3 || p.Groups[1].Requests != 2 {
		t.Fatalf("projects %+v", p.Groups)
	}
	a := portPinnedGroupView(t, s, o, aggregate.ByAgent)
	if len(a.Groups) != 3 || a.Groups[0].Requests != 2 || a.Groups[1].Requests != 3 {
		t.Fatalf("applications %+v", a.Groups)
	}
	for i, want := range []uint64{4, 1} {
		d := fmt.Sprintf("2026-08-%02d", i+1)
		one := o
		one.Range.From, one.Range.To = &d, &d
		only := portPinnedGroupView(t, s, one, aggregate.ByDay)
		if only.Totals.Requests != want {
			t.Fatalf("dated %s has %+v", d, only.Totals)
		}
	}
	h, err := s.QueryBegin(t.Context(), o, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release(h.QueryID)
	limit := 2
	f := query.EventFilter{Limit: &limit}
	ids := map[string]bool{}
	var detailCost decimal.Decimal
	for _, want := range []int{2, 2, 1} {
		page, err := s.QueryEvents(t.Context(), h.QueryID, f)
		if err != nil || page.Total != all.Requests || len(page.Rows) != want {
			t.Fatalf("golden row page %+v %v", page, err)
		}
		for _, row := range page.Rows {
			if ids[row.RowID] {
				t.Fatal("duplicated row on a page", row.RowID)
			}
			ids[row.RowID] = true
			if row.CostUSD != nil {
				detailCost, err = detailCost.CheckedAdd(*row.CostUSD)
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		f.Before = &page.Rows[len(page.Rows)-1].Cursor
	}
	if len(ids) != 5 || detailCost.String() != all.CostUSD.String() {
		t.Fatalf("summary/row mismatch rows=%v cost=%s", ids, detailCost)
	}
	for i, app := range []model.AgentKind{model.ClaudeCode, model.Codex} {
		one := o
		one.Agent = &app
		only := portPinnedGroupView(t, s, one, aggregate.ByDay)
		if only.Totals.Requests != uint64(i+2) {
			t.Fatalf("isolating %s got %d", app, only.Totals.Requests)
		}
	}
	normalize := func(r report.SummaryReport) report.SummaryReport {
		r.GeneratedAt, r.QueryID = "", ""
		for i := range r.Sources {
			r.Sources[i].Stats.DuplicatesDropped = 0
		}
		return r
	}
	warm := portPinnedGroupView(t, s, o, aggregate.ByDay)
	o.Refresh = true
	refreshed := portPinnedGroupView(t, s, o, aggregate.ByDay)
	if !reflect.DeepEqual(normalize(cold), normalize(warm)) || !reflect.DeepEqual(normalize(cold), normalize(refreshed)) {
		t.Fatal("cold, warm and refreshed report wire facts differed")
	}
}
