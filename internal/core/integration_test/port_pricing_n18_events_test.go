package integration_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortN18SplitClaudeEventsReachHistoryAndDrill(t *testing.T) {
	// n18_cache_tier_pricing.rs:301/588. Pin raw split JSONL, exact row money,
	// flat four-bucket summary, and loss of split granularity in a mixed group.
	const m = 1_000_000
	root := testutil.RecycledTempDir(t)
	claude, data := filepath.Join(root, "claude"), filepath.Join(root, "data")
	const rules = "[[model]]\nprefix='claude-sonnet-4-5'\ninput=3.0\noutput=15.0\ncache_read=0.3\ncache_write=3.75\ncache_write_5m=3.75\ncache_write_1h=6.0\n"
	portWrite(t, filepath.Join(data, "pricing.toml"), rules)
	const source = `{"type":"assistant","timestamp":"2026-07-17T08:00:%02d.000Z","sessionId":"s1","message":{"id":%q,"model":"claude-sonnet-4-5","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":%d,"cache_read_input_tokens":0`
	const split = `,"cache_creation":{"ephemeral_5m_input_tokens":%d,"ephemeral_1h_input_tokens":%d}`
	const end = "}}}"
	type rowFixture struct {
		id, cost          string
		total, five, hour uint64
		split             bool
	}
	for _, tc := range []struct {
		label     string
		rows      []rowFixture
		flat      uint64
		sum       string
		estimated bool
	}{
		{"exact_single_with_split", []rowFixture{{"m1", "9.75", 2 * m, m, m, true}}, 2 * m, "9.75", false},
		{"mixed_exact_and_estimated", []rowFixture{{"a", "3.75", m, m, 0, true}, {"b", "6", m, 0, m, true}, {"c", "3.75", m, 0, 0, false}}, 3 * m, "13.5", true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			path := filepath.Join(claude, tc.label)
			var b strings.Builder
			want := make(map[string]rowFixture)
			for i, ev := range tc.rows {
				want[ev.id] = ev
				tail := ""
				if ev.split {
					tail = fmt.Sprintf(split, ev.five, ev.hour)
				}
				b.WriteString(fmt.Sprintf(source, i+1, ev.id, ev.total) + tail + end + "\n")
			}
			portWrite(t, filepath.Join(path, "s.jsonl"), b.String())
			opts := portModelOptions(filepath.Join(data, tc.label), []report.SourcePlan{{Agent: model.ClaudeCode, Root: path}})
			opts.PricingPaths.External = filepath.Join(data, "pricing.toml")
			opts.AsOf = time.Date(2026, 7, 18, 0, 0, 0, 0, time.UTC)
			s := portModelService(t, opts)
			ctx := context.Background()
			r, err := s.Summary(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			g := r.Totals
			if g.Tokens.CacheWrite.String() != fmt.Sprint(tc.flat) || g.Tokens.Total().String() != fmt.Sprint(tc.flat) ||
				g.CostUSD.String() != tc.sum || g.Requests != uint64(len(tc.rows)) ||
				g.Tokens.CacheWriteSplitKnown == tc.estimated || g.CacheWriteSplitEstimated != tc.estimated ||
				!g.UnknownTokens.CacheWrite.IsZero() {
				t.Fatalf("split evidence changed persisted cost or totals: %+v", g)
			}
			drill, err := s.QueryEvents(ctx, r.QueryID, query.EventFilter{})
			if err != nil || len(drill.Rows) != len(tc.rows) {
				t.Fatalf("split drill=%+v, %v", drill, err)
			}
			var money decimal.Decimal
			for _, row := range drill.Rows {
				expected, ok := want[row.RecordID]
				if !ok || row.CostUSD == nil || row.CostUSD.String() != expected.cost || row.CostBreakdown == nil ||
					row.CostBreakdown.Unknown.CacheWrite != 0 {
					t.Fatalf("wrong real split row: %+v", row)
				}
				delete(want, row.RecordID)
				five, hour := row.CacheWrite5m, row.CacheWrite1h
				if (five != nil) != expected.split || (hour != nil) != expected.split || row.CacheWrite.String() != fmt.Sprint(expected.total) {
					t.Fatalf("split data was not preserved in row: %+v", row)
				}
				if expected.split && (five.String() != fmt.Sprint(expected.five) || hour.String() != fmt.Sprint(expected.hour)) {
					t.Fatalf("wrong stored split contributions: %+v", row)
				}
				if row.CostBreakdown.Complete != expected.split || row.CostBreakdown.CacheWriteSplitEstimated == expected.split {
					t.Fatalf("split estimate bit did not follow exact event: %+v", row.CostBreakdown)
				}
				money, err = money.CheckedAdd(*row.CostUSD)
				if err != nil {
					t.Fatal(err)
				}
			}
			if len(want) != 0 || money.Cmp(g.CostUSD) != 0 {
				t.Fatalf("request cost sum %s differs from flat grouped %s, pending %v", money, g.CostUSD, want)
			}
		})
	}
}
