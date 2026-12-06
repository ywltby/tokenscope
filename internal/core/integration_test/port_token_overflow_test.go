package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortGiantCCSTokenBucketsAcrossDurableCoverage(t *testing.T) {
	const hi = math.MaxUint64 - 10
	const bigDetail, bigRollup, half = "18446744073709551625", "18446744073709551665", "9223372036854775807"
	for _, kind := range []string{"noDetails", "detailWinsA", "rollupWinsB", "giantFourBuckets", "costBreakdown"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			root := testutil.RecycledTempDir(t)
			const name = "claude-big-safe"
			withPrice := kind == "giantFourBuckets" || kind == "costBreakdown"
			if withPrice {
				portWrite(t, filepath.Join(root, "pricing-modelsdev.json"), `{"v":4,"synced_at":"2026-11-27T00:00:00Z","entries":[{"id":"anthropic/claude-big-safe","name":"Claude Big Safe","input":3}]}`)
			}
			db, err := history.Open(ctx, filepath.Join(root, "history.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			const day = "2026-07-17"
			event := func(i int, tokens model.TokenCounts) history.EventWrite {
				at := time.Date(2026, 7, 17, 8+i, 0, 0, 0, time.UTC)
				return history.EventWrite{EventKey: fmt.Sprintf("event-%d", i), App: model.ClaudeCode, TS: at, ObservedAt: at,
					ModelRaw: name, ModelIdentity: "claudebigsafe", Tokens: tokens, Precedence: history.NativeLog}
			}
			roll := func(provider string, count uint64, tokens model.TokenCounts) history.DailyRollupWrite {
				return history.DailyRollupWrite{LogicalSource: "ccs", Day: day, SourceTZ: "Asia/Shanghai", App: model.ClaudeCode,
					ProviderID: provider, Model: name, RequestCount: count, Tokens: tokens, InputSemantics: 2}
			}
			var rows []history.DailyRollupWrite
			if kind == "detailWinsA" || kind == "rollupWinsB" {
				w, err := db.WriteCollected(ctx, []history.EventWrite{event(0, portTokens(hi, 0, 0, 0)), event(1, portTokens(20, 0, 0, 0))}, nil)
				if err != nil || w.Inserted != 2 || w.InsertedTokens.Input.String() != bigDetail {
					t.Fatalf("batch aggregate %+v: %v", w, err)
				}
			}
			switch kind {
			case "noDetails":
				rows = []history.DailyRollupWrite{roll("a", 1, portTokens(hi, 0, 0, 0)), roll("b", 1, portTokens(20, 0, 0, 0))}
			case "detailWinsA":
				rows = []history.DailyRollupWrite{roll("small", 1, portTokens(100, 0, 0, 0))}
			case "rollupWinsB":
				rows = []history.DailyRollupWrite{roll("a", 2, portTokens(hi, 0, 0, 0)), roll("b", 1, portTokens(60, 0, 0, 0))}
			case "giantFourBuckets":
				rows = []history.DailyRollupWrite{roll("giant", 5, portTokens(math.MaxInt64, math.MaxInt64, math.MaxInt64, 10))}
			case "costBreakdown":
				if w, err := db.WriteCollected(ctx, []history.EventWrite{event(0, portTokens(9007199254740993, 9007199254740995, 0, 0))}, nil); err != nil || w.Inserted != 1 {
					t.Fatalf("native request for JS precision %+v %v", w, err)
				}
			}
			if len(rows) != 0 {
				run := history.ImportRunRecord{LogicalSource: "ccs", SourcePath: "synthetic", SourceSchema: "test",
					StartedUTC: "2026-07-18T00:00:00Z", Status: "committed", ImportRevision: 2}
				if r, err := db.ApplyRollupImport(ctx, rows, history.KeepExisting, run, nil); err != nil || r.Rollups.Inserted != uint64(len(rows)) {
					t.Fatalf("rollup insertion %+v %v", r, err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			s := portService(t)
			o := portReportOptions(root, []report.SourcePlan{})
			tz := "Asia/Shanghai"
			o.Timezone = &tz
			o.AsOf = time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC)
			h, err := s.QueryBegin(ctx, o, true)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Release(h.QueryID)
			sum, err := s.QuerySummary(ctx, h.QueryID)
			if err != nil {
				t.Fatal(err)
			}
			page, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{})
			if err != nil || len(page.Rows) == 0 {
				t.Fatalf("details %+v %v", page, err)
			}
			row := page.Rows[0]
			switch kind {
			case "noDetails":
				if sum.Totals.Tokens.Input.String() != bigDetail || sum.Totals.UnknownTokens.Input.String() != bigDetail || len(page.Rows) != 1 ||
					row.Input.String() != bigDetail || row.Rollup == nil || row.Rollup.UnknownTokens.Input.String() != bigDetail {
					t.Fatalf("merged large amounts total=%+v row=%+v", sum.Totals, row)
				}
				if raw := giantRowJSON(t, row)["input"]; raw != bigDetail {
					t.Fatalf("not a JSON decimal string: %T %v", raw, raw)
				}
				if raw := giantRowJSON(t, sum.Totals)["tokens"].(map[string]any)["input"]; raw != bigDetail {
					t.Fatalf("summary input not a JSON decimal string: %T %v", raw, raw)
				}
			case "detailWinsA":
				if sum.Totals.Tokens.Input.String() != bigDetail || sum.RollupCoverage.DetailSelectedBuckets != 1 || len(page.Rows) != 2 || row.Rollup != nil {
					t.Fatalf("class A lost exact tokens: %+v %+v %+v", sum.Totals, sum.RollupCoverage, page.Rows)
				}
			case "rollupWinsB":
				i := slices.IndexFunc(page.Rows, func(row query.EventRow) bool { return row.Rollup != nil })
				if sum.Totals.Tokens.Input.String() != bigRollup || sum.RollupCoverage.CoveredBuckets != 1 || sum.RollupCoverage.CoveredDetailTokens.Input.String() != bigDetail ||
					i < 0 || page.Rows[i].Input.String() != bigRollup {
					t.Fatalf("class B lost exact tokens: %+v %+v %+v", sum.Totals, sum.RollupCoverage, page.Rows)
				}
			case "giantFourBuckets":
				ur := sum.Totals.UnknownTokens
				if row.Rollup == nil || row.Input.String() != half || row.Output.String() != half || row.CacheWrite.String() != half || row.CacheRead.String() != "10" ||
					sum.Totals.Tokens.Input.String() != half || sum.Totals.Tokens.Output.String() != half || sum.Totals.Tokens.CacheWrite.String() != half ||
					sum.Totals.Tokens.CacheRead.String() != "10" || !sum.Totals.HasEstimatedCost || !sum.Totals.CostPartiallyUnknown || ur.Output.String() != half {
					t.Fatalf("four-bucket sum must not wrap: %+v %+v", sum.Totals, row)
				}
			case "costBreakdown":
				obj := giantRowJSON(t, row)
				match := func(g any, x any) {
					t.Helper()
					if g != x {
						t.Fatalf("JSON value/type: %T %v != %T %v", g, g, x, x)
					}
				}
				match(obj["input"], "9007199254740993")
				match(obj["output"], "9007199254740995")
				bd, ok := obj["cost_breakdown"].(map[string]any)
				if !ok {
					t.Fatalf("missing breakdown in %v", obj)
				}
				match(bd["basis_value"], "9007199254740993")
				unknown := bd["unknown"].(map[string]any)
				match(unknown["output"], "9007199254740995")
				match(unknown["input"], json.Number("0"))
				lines := map[string]any{}
				for _, l := range bd["lines"].([]any) {
					m := l.(map[string]any)
					lines[m["kind"].(string)] = m["tokens"]
				}
				match(lines["input"], "9007199254740993")
				match(lines["output"], "9007199254740995")
			}
		})
	}
}

func giantRowJSON(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		t.Fatal(err)
	}
	return obj
}
