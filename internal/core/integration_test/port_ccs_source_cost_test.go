package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const (
	portFeeDay20 = "2026-09-20"
	portFeeDay21 = "2026-09-21"
	portFeeDay22 = "2026-09-22"
	portFeeOpus  = "claude-opus-4-7"
)

type portCCSFeeRow struct {
	day, key, fee     string
	requests, in, out int64
}

func portCCSFeeFixture(t *testing.T, rows []portCCSFeeRow, repeat bool) (string, report.SummaryOptions) {
	t.Helper()
	root := testutil.RecycledTempDir(t)
	ctx := t.Context()
	if len(rows) > 0 {
		path := portNewCCSFeeSource(t, root, rows)
		before := goldenRead(t, path)
		clock := func() time.Time { return time.Date(2026, 9, 21, 11, 0, 0, 0, time.UTC) }
		db, err := history.OpenWithClock(ctx, filepath.Join(root, "data", "history.db"), clock)
		if err != nil {
			t.Fatal(err)
		}
		i := ccsimport.NewImporterWithClock(db, clock)
		commit := func() ccsimport.ImportReport {
			t.Helper()
			plan, err := i.Preview(ctx, path, ccsimport.PreviewOptions{AcceptanceRoot: root, MaxSourceBytes: 2 << 20, SourceDayTimezone: "Asia/Shanghai"})
			if err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
			report, err := i.Commit(ctx, plan.PlanID, history.KeepExisting, true)
			if err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
			return report
		}
		first := commit()
		if first.RollupsSnapshotted != uint64(len(rows)) || first.RollupsConflicted != 0 || first.RequestsInserted != 0 {
			_ = db.Close()
			t.Fatalf("first source fee import: %+v", first)
		}
		if repeat {
			second := commit()
			if second.RollupsSnapshotted != 0 || second.RollupsConflicted != 0 || second.GenerationAfter != first.GenerationAfter {
				_ = db.Close()
				t.Fatalf("identical fee snapshot reimport mutated history: first=%+v second=%+v", first, second)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if after := goldenRead(t, path); !bytes.Equal(before, after) {
			t.Fatal("preview or commit wrote the external SQLite DB")
		}
	}
	return root, portCCSFeeOptions(root)
}

func portNewCCSFeeSource(t *testing.T, root string, rows []portCCSFeeRow) string {
	t.Helper()
	path := filepath.Join(root, "cc-switch.db")
	source, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := source.Close(); err != nil {
			t.Error(err)
		}
	}()
	ctx := t.Context()
	const schema = `PRAGMA user_version=20;
CREATE TABLE proxy_request_logs(request_id TEXT,app_type TEXT,provider_id TEXT,model TEXT,
input_tokens INTEGER,output_tokens INTEGER,cache_read_tokens INTEGER,cache_creation_tokens INTEGER,
created_at INTEGER,data_source TEXT,input_token_semantics INTEGER,total_cost_usd TEXT);
CREATE TABLE usage_daily_rollups(date TEXT,app_type TEXT,provider_id TEXT,model TEXT,request_model TEXT,
request_count INTEGER,input_tokens INTEGER,output_tokens INTEGER,cache_read_tokens INTEGER,
cache_creation_tokens INTEGER,input_token_semantics INTEGER,total_cost_usd TEXT);`
	if _, err = source.ExecContext(ctx, schema); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		var fee any
		if row.fee != "" {
			fee = row.fee
		}
		if _, err = source.ExecContext(ctx, `INSERT INTO usage_daily_rollups VALUES(?,'claude','p1',?,'',?,?,?,0,0,0,?)`,
			row.day, row.key, row.requests, row.in, row.out, fee); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func portCCSFeeOptions(root string) report.SummaryOptions {
	opts := portReportOptions(filepath.Join(root, "data"), []report.SourcePlan{{Agent: model.ClaudeCode, Root: filepath.Join(root, "claude")}})
	zone := "Asia/Shanghai"
	opts.Timezone, opts.By, opts.AsOf = &zone, aggregate.ByDay, time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC)
	return opts
}

func portCCSFeeDetail(t *testing.T, root, id, key, day string, input int64) {
	t.Helper()
	portCCSFeeDetailAt(t, root, id, key, day+"T10:00:00.000+08:00", input)
}

func portCCSFeeDetailAt(t *testing.T, root, id, key, stamp string, input int64) {
	t.Helper()
	line := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":"fee-session","message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`+"\n", stamp, id, key, input)
	portWrite(t, filepath.Join(root, "claude", "proj", id+".jsonl"), line)
}

func portCCSFeeView(t *testing.T, s *report.Service, opts report.SummaryOptions) report.SummaryReport {
	t.Helper()
	v, err := s.Summary(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func portCCSFeeAssert(t *testing.T, g aggregate.Group, fee, state, detail string, unknown bool) {
	t.Helper()
	if portFeeValue(g.SourceCostUSD) != fee || g.SourceCostState != state || g.CostDetail != detail || g.UnknownPricing != unknown {
		t.Fatalf("%s source cost/detail/unknown: %+v, want %q/%q/%q/%t", g.Key, g, fee, state, detail, unknown)
	}
}

func TestPortCCSSourceFeeAmountsSurviveReimportRestartAndDateScope(t *testing.T) {
	_, opts := portCCSFeeFixture(t, []portCCSFeeRow{{portFeeDay20, portFeeOpus, "7.25", 10, 1000, 0}, {portFeeDay21, portFeeOpus, "1.75", 5, 500, 0}}, true)
	first := portService(t)
	v := portCCSFeeView(t, first, opts)
	if len(v.Groups) != 3 || v.Groups[0].Key != portFeeDay20 || v.Groups[1].Key != portFeeDay21 || v.RollupCoverage.RollupBuckets != 2 {
		t.Fatalf("two day source fees: %+v", v)
	}
	portCCSFeeAssert(t, v.Groups[0], "7.25", "full", "rollup_only", false)
	portCCSFeeAssert(t, v.Groups[1], "1.75", "full", "rollup_only", false)
	portCCSFeeAssert(t, v.Totals, "9", "full", "rollup_only", false)
	if !v.Totals.CostUSD.IsZero() || v.Totals.UnknownReason != "" || !v.Totals.UnknownTokens.Total().IsZero() || portFeeValue(v.Totals.TotalCostUSD) != "9" {
		t.Fatalf("adopted fees must not be estimated again: %+v", v.Totals)
	}
	first.Release(v.QueryID)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := portService(t)
	v = portCCSFeeView(t, second, opts)
	portCCSFeeAssert(t, v.Totals, "9", "full", "rollup_only", false)
	second.Release(v.QueryID)
	day := portFeeDay21
	opts.Range.From, opts.Range.To = &day, &day
	v = portCCSFeeView(t, second, opts)
	defer second.Release(v.QueryID)
	if len(v.Groups) != 2 || v.Groups[0].Key != day || v.Totals.Requests != 5 {
		t.Fatalf("source fee date scope: %+v", v)
	}
	portCCSFeeAssert(t, v.Totals, "1.75", "full", "rollup_only", false)
}

func TestPortCCSSourceFeeCoverageStatesAndNormalizedModelGroups(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, fee, state string
		unknown                         bool
	}{
		{"sum_normalized_models", "7.25", "1.75", "9", "full", false},
		{"explicit_zero", "0", "0", "0", "full", false},
		{"zero_and_null", "0", "", "0", "partial", true},
		{"known_and_null", "7.25", "", "7.25", "partial", true},
		{"missing_both", "", "", "", "absent", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, opts := portCCSFeeFixture(t, []portCCSFeeRow{{portFeeDay20, portFeeOpus, tc.first, 3, 300, 0}, {portFeeDay20, "claude-opus-4.7", tc.second, 2, 200, 0}}, false)
			opts.By = aggregate.ByModel
			s := portService(t)
			v := portCCSFeeView(t, s, opts)
			defer s.Release(v.QueryID)
			if len(v.Groups) != 2 || v.Totals.Requests != 5 {
				t.Fatalf("source fee variants should remain one logical model group: %+v", v)
			}
			for _, g := range v.Groups {
				portCCSFeeAssert(t, g, tc.fee, tc.state, "rollup_only", tc.unknown)
			}
		})
	}
}

func TestPortCCSSourceFeeFollowsSelectedCoverageAndDetailRows(t *testing.T) {
	for _, tc := range []struct {
		name, fee, state, detail                    string
		rows                                        []portCCSFeeRow
		before, later, selected, covered, conflicts uint64
		input                                       string
	}{
		{"A_detail_selected_no_source_fee", "", "", "", []portCCSFeeRow{{portFeeDay20, portFeeOpus, "5.55", 1, 100, 0}}, 100, 0, 1, 0, 0, "100"},
		{"B_source_once_and_post_snapshot_detail", "7.25", "full", "mixed", []portCCSFeeRow{{portFeeDay20, portFeeOpus, "7.25", 10, 1000, 0}}, 100, 200, 0, 1, 0, "1200"},
		{"C_crossed_components_no_unselected_fee", "", "", "", []portCCSFeeRow{{portFeeDay20, portFeeOpus, "9.99", 1, 100, 500}}, 200, 0, 0, 0, 1, "200"},
		{"pure_detail_omits_both_fields", "", "", "", nil, 0, 200, 0, 0, 0, "200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := portCCSFeeFixture(t, tc.rows, false)
			if tc.before != 0 {
				portCCSFeeDetail(t, root, "m1", portFeeOpus, portFeeDay20, int64(tc.before))
			}
			if tc.later != 0 {
				portCCSFeeDetail(t, root, "m2", portFeeOpus, portFeeDay22, int64(tc.later))
			}
			opts.By = aggregate.ByModel
			s := portService(t)
			v := portCCSFeeView(t, s, opts)
			defer s.Release(v.QueryID)
			if len(v.Groups) != 2 || v.Totals.Tokens.Input.String() != tc.input || v.RollupCoverage.DetailSelectedBuckets != tc.selected ||
				v.RollupCoverage.CoveredBuckets != tc.covered || v.RollupCoverage.UnresolvedBuckets != tc.conflicts {
				t.Fatalf("adopted coverage versus durable source fee: %+v", v)
			}
			for _, g := range v.Groups {
				portCCSFeeAssert(t, g, tc.fee, tc.state, tc.detail, true)
			}
			if tc.detail == "" {
				wire, err := json.Marshal(v.Groups[0])
				if err != nil || bytes.Contains(wire, []byte(`"cost_detail"`)) || bytes.Contains(wire, []byte(`"source_cost_state"`)) {
					t.Fatalf("pure detail legacy wire: %s %v", wire, err)
				}
			}
			if tc.later > 0 {
				page, err := s.QueryEvents(t.Context(), v.QueryID, query.EventFilter{})
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, row := range page.Rows {
					if row.RecordID == "m2" {
						found = true
						if row.Rollup != nil || row.CostUSD != nil || row.CoveredByRollup != nil {
							t.Fatalf("independent detail improperly inherited rollup source cost: %+v", row)
						}
					}
				}
				if !found {
					t.Fatalf("independent detail absent: %+v", page)
				}
			}
		})
	}
}

func TestPortCCSSourceFeeMixedAndPureRollupGroupsSurfaceDistinctBasis(t *testing.T) {
	root, opts := portCCSFeeFixture(t, []portCCSFeeRow{
		{portFeeDay20, portFeeOpus, "7.25", 10, 1000, 0},
		{portFeeDay20, "mimo-v2-5", "1.75", 4, 400, 0},
	}, false)
	portCCSFeeDetail(t, root, "mimo-after", "mimo-v2-5", portFeeDay22, 50)
	opts.By = aggregate.ByModel
	s := portService(t)
	v := portCCSFeeView(t, s, opts)
	defer s.Release(v.QueryID)
	if len(v.Groups) != 3 || v.Groups[0].Key != "anthropic/claudeopus47" || v.Groups[1].Key != "xiaomi/mimov25" || v.Totals.Requests != 15 {
		t.Fatalf("mixed contribution groups: %+v / %+v", v.Groups, v.Totals)
	}
	portCCSFeeAssert(t, v.Groups[0], "7.25", "full", "rollup_only", false)
	portCCSFeeAssert(t, v.Groups[1], "1.75", "full", "mixed", true)
	portCCSFeeAssert(t, v.Totals, "9", "full", "mixed", true)
}

func TestPortCCSFeeCompositionIsIndependentOfGroupingAndPriceEvidence(t *testing.T) {
	p := portRollupPrices(t, portFeePrices, "")
	e := model.UsageEvent{TS: portRollupStamp(t, "2026-11-14T00:00:00Z"), Agent: model.ClaudeCode, Model: "full-model", InputTokens: 1_000_000}
	for _, by := range []aggregate.GroupBy{aggregate.ByModel, aggregate.ByDay, aggregate.ByAgent, aggregate.ByProject} {
		for _, raw := range []string{"full-model", "separate-model"} {
			r := portFeeRollup(t, raw, "2026-11-13", portTokens(2_000_000, 0, 0, 0), "7.25")
			result, err := aggregate.AggregateWithRollups([]model.UsageEvent{e}, []aggregate.RollupContribution{r}, by, time.UTC, p)
			if err != nil || result.Totals.CostUSD.String() != "1" || portFeeValue(result.Totals.TotalCostUSD) != "8.25" {
				t.Fatalf("%s/%s, source and model pricing lanes: %+v %v", by, raw, result, err)
			}
			portCCSFeeAssert(t, result.Totals, "7.25", "full", "mixed", false)
		}
	}
	e.Model = "unpriced-model"
	r := portFeeRollup(t, "other-unpriced-model", "2026-11-13", portTokens(2_000_000, 0, 0, 0), "")
	result, err := aggregate.AggregateWithRollups([]model.UsageEvent{e}, []aggregate.RollupContribution{r}, aggregate.ByModel, time.UTC, p)
	if err != nil || !result.Totals.CostUSD.IsZero() || result.Totals.TotalCostUSD != nil {
		t.Fatalf("mixed contributors and no price evidence: %+v %v", result, err)
	}
	portCCSFeeAssert(t, result.Totals, "", "absent", "mixed", true)
}
