package integration_test

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

type portCoverageDetail struct {
	hour   int
	tokens model.TokenCounts
}

func portTokens(in, out, write, read uint64) model.TokenCounts {
	return model.TokenCounts{Input: in, Output: out, CacheWrite: write, CacheRead: read}
}

// ccs_rollup_source_selection.rs: every choice is exercised through stored
// facts and public report/query APIs, rather than only the classifier.
func TestPortCCSSelectionPersistsABCBoundariesAndExactDetail(t *testing.T) {
	d1, d2 := portCoverageDetail{1, portTokens(50, 7, 12, 18)}, portCoverageDetail{2, portTokens(50, 7, 13, 18)}
	equal := portCoverageDetail{1, portTokens(20, 2, 3, 4)}
	type testCase struct {
		name                              string
		rollupRows                        uint64
		rollupTokens                      model.TokenCounts
		detail                            []portCoverageDetail
		req                               uint64
		total, covered                    model.TokenCounts
		choice                            string
		revision                          int64
		detach, checkPriced, checkRestart bool
	}
	for _, c := range []testCase{
		{name: "detail_dominates_each_bucket_selects_detail_without_conflict", rollupRows: 2, rollupTokens: portTokens(100, 10, 20, 30),
			detail: []portCoverageDetail{d1, d2}, req: 2, total: portTokens(100, 14, 25, 36), choice: "A"},
		{name: "equal_tokens_with_extra_zero_usage_requests_keep_detail_count", rollupRows: 3, rollupTokens: portTokens(50, 5, 10, 15),
			detail: []portCoverageDetail{{1, portTokens(30, 3, 6, 9)}, {2, portTokens(20, 2, 4, 6)}, {hour: 3}, {hour: 4}, {hour: 5}}, req: 5, total: portTokens(50, 5, 10, 15), choice: "A"},
		{name: "identical_bucket_prefers_detail_for_legacy_batches", rollupRows: 1, rollupTokens: equal.tokens,
			detail: []portCoverageDetail{equal}, req: 1, total: equal.tokens, choice: "A", revision: 1},
		{name: "identical_bucket_prefers_detail_for_unlinked_batches", rollupRows: 1, rollupTokens: equal.tokens,
			detail: []portCoverageDetail{equal}, req: 1, total: equal.tokens, choice: "A", detach: true},
		{name: "identical_bucket_keeps_request_level_pricing_and_project", rollupRows: 1, rollupTokens: equal.tokens,
			detail: []portCoverageDetail{equal}, req: 1, total: equal.tokens, choice: "A", checkPriced: true},
		{name: "rollup_supplements_partial_detail_and_post_snapshot_request", rollupRows: 10, rollupTokens: portTokens(1000, 100, 200, 300),
			detail: []portCoverageDetail{{1, portTokens(100, 10, 20, 30)}, {7, portTokens(200, 20, 40, 60)}}, req: 11, total: portTokens(1200, 120, 240, 360), covered: portTokens(100, 10, 20, 30), choice: "B"},
		{name: "post_snapshot_requests_do_not_prove_old_rollup_is_covered", rollupRows: 10, rollupTokens: portTokens(1000, 100, 200, 300),
			detail: []portCoverageDetail{{1, portTokens(10, 1, 2, 3)}, {7, portTokens(600, 60, 120, 180)}, {8, portTokens(600, 60, 120, 180)}, {9, portTokens(600, 60, 120, 180)}},
			req:    13, total: portTokens(2800, 280, 560, 840), covered: portTokens(10, 1, 2, 3), choice: "B"},
		{name: "crossed_buckets_conflict_keeps_explicit_typed_diagnostic", rollupRows: 2, rollupTokens: portTokens(100, 10, 20, 30),
			detail: []portCoverageDetail{{1, portTokens(120, 5, 20, 30)}}, req: 1, total: portTokens(120, 5, 20, 30), choice: "crossed_token_buckets"},
		{name: "opposed_request_and_token_directions_are_not_a_superset", rollupRows: 3, rollupTokens: portTokens(500, 0, 0, 0),
			detail: []portCoverageDetail{{1, portTokens(100, 0, 0, 0)}, {2, portTokens(100, 0, 0, 0)}, {3, portTokens(100, 0, 0, 0)}, {4, portTokens(100, 0, 0, 0)}},
			req:    4, total: portTokens(400, 0, 0, 0), choice: "opposed_requests_tokens"},
		{name: "selection_is_consistent_across_both_query_paths_and_restart", rollupRows: 2, rollupTokens: portTokens(100, 10, 20, 30),
			detail: []portCoverageDetail{d1, d2}, req: 2, total: portTokens(100, 14, 25, 36), choice: "A", checkRestart: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			root := testutil.RecycledTempDir(t)
			data := filepath.Join(root, "owned")
			project := filepath.ToSlash(filepath.Join(root, "project"))
			const modelName = "synthetic-coverage-model"
			portWrite(t, filepath.Join(data, "pricing.toml"), "[[model]]\nprefix = \""+modelName+"\"\ninput = 3.0\noutput = 15.0\ncache_write = 3.75\ncache_read = 0.3\n")
			path := filepath.Join(data, "history.db")
			db, err := history.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			roll := history.DailyRollupWrite{LogicalSource: "ccs", Day: "2026-09-18", SourceTZ: "UTC", App: model.ClaudeCode, ProviderID: "p1", Model: modelName,
				RequestCount: c.rollupRows, Tokens: c.rollupTokens, InputSemantics: 2}
			revision := c.revision
			if revision == 0 {
				revision = 2
			}
			run := history.ImportRunRecord{LogicalSource: "ccs", SourcePath: "synthetic", SourceSchema: "test", StartedUTC: "2026-09-18T06:00:00Z", Status: "committed", ImportRevision: revision}
			if r, err := db.ApplyRollupImport(ctx, []history.DailyRollupWrite{roll}, history.KeepExisting, run, nil); err != nil || r.Rollups.Inserted != 1 {
				t.Fatalf("seed rollup=%+v %v", r, err)
			}
			var writes []history.EventWrite
			for i, detail := range c.detail {
				key := fmt.Sprintf("event-%d", i)
				at := time.Date(2026, 9, 18, detail.hour, 0, 0, 0, time.UTC)
				writes = append(writes, history.EventWrite{EventKey: key, App: model.ClaudeCode, TS: at, ObservedAt: at, ModelRaw: modelName,
					ModelIdentity: "syntheticcoveragemodel", RecordID: &key, ProjectKey: &project, SessionInitialCWD: &project, EventCWD: &project,
					Tokens: detail.tokens, Precedence: history.NativeLog})
			}
			if w, err := db.WriteCollected(ctx, writes, nil); err != nil || w.Inserted != uint64(len(writes)) {
				t.Fatalf("seed details=%+v %v", w, err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if c.detach {
				sql, err := sqliteengine.OpenReadWrite(path, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = sql.ExecContext(ctx, "UPDATE ccs_daily_usage SET import_run_id = NULL")
				if closeErr := sql.Close(); err != nil || closeErr != nil {
					t.Fatalf("detach old batch: %v %v", err, closeErr)
				}
			}
			s := portService(t)
			opts := portReportOptions(data, []report.SourcePlan{})
			opts.By = aggregate.ByDay
			if c.checkPriced {
				opts.By = aggregate.ByProject
			}
			inspect := func(r report.SummaryReport) {
				t.Helper()
				cov := r.RollupCoverage
				if r.Totals.Requests != c.req || cov.RollupBuckets != 0 || cov.LegacyBoundary != nil || cov.MultiBatchBoundary != nil ||
					len(r.Warnings) != 0 {
					t.Fatalf("summary requests=%d; coverage=%+v warnings=%v", r.Totals.Requests, cov, r.Warnings)
				}
				portAssertBuckets(t, r.Totals.Tokens, c.total)
				portAssertBuckets(t, cov.CoveredDetailTokens, c.covered)
				switch c.choice {
				case "A":
					if cov.DetailSelectedBuckets != 1 || cov.CoveredBuckets != 0 || cov.UnresolvedBuckets != 0 ||
						len(cov.ConflictKinds) != 0 || r.Totals.UnknownReason != "" {
						t.Fatalf("A expected: %+v", cov)
					}
				case "B":
					if cov.CoveredBuckets != 1 || cov.DetailSelectedBuckets != 0 || cov.UnresolvedBuckets != 0 || len(cov.ConflictKinds) != 0 {
						t.Fatalf("B expected: %+v", cov)
					}
				default:
					if cov.UnresolvedBuckets != 1 || cov.DetailSelectedBuckets != 0 || cov.CoveredBuckets != 0 ||
						!reflect.DeepEqual(cov.ConflictKinds, []string{c.choice}) {
						t.Fatalf("C expected: %+v", cov)
					}
					portAssertBuckets(t, cov.UnresolvedCoveredTokens, c.rollupTokens)
				}
			}
			summary, err := s.Summary(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			inspect(summary)
			page, err := s.QueryEvents(ctx, summary.QueryID, query.EventFilter{})
			if err != nil {
				t.Fatal(err)
			}
			details, chosen, covered := 0, 0, 0
			for _, r := range page.Rows {
				if r.Rollup != nil {
					chosen++
					continue
				}
				details++
				if r.CoveredByRollup != nil {
					covered++
				}
			}
			wantChosen, wantCovered := 0, 0
			if c.choice == "B" {
				wantChosen, wantCovered = 1, 1
			}
			if details != len(c.detail) || chosen != wantChosen || covered != wantCovered || page.Total != uint64(len(c.detail)+wantChosen) {
				t.Fatalf("drill details=%d rollups=%d coverage markers=%d total=%d", details, chosen, covered, page.Total)
			}
			if c.checkPriced {
				r := page.Rows[0]
				if len(summary.Groups) != 2 || summary.Groups[0].Key != project || summary.Totals.CostUSD.String() != "0.00010245" ||
					!summary.Totals.UnknownTokens.Total().IsZero() || r.Project != project || r.CostUSD == nil || r.CostUSD.String() != "0.00010245" ||
					r.CostBreakdown == nil {
					t.Fatalf("equal rollup replaced priced request or project: %+v / %+v", summary.Totals, r)
				}
			}
			if !s.Release(summary.QueryID) {
				t.Fatal("query leaked")
			}
			if c.checkRestart {
				for _, by := range []aggregate.GroupBy{aggregate.ByDay, aggregate.ByModel, aggregate.ByProject, aggregate.ByAgent} {
					opts.By = by
					frozen, err := s.QueryBegin(ctx, opts, true)
					if err != nil {
						t.Fatal(err)
					}
					logical, err := s.QuerySummary(ctx, frozen.QueryID)
					if err != nil {
						t.Fatal(err)
					}
					inspect(logical)
					limit := 1
					p1, err := s.QueryEvents(ctx, frozen.QueryID, query.EventFilter{Limit: &limit})
					if err != nil || p1.Total != 2 || len(p1.Rows) != 1 {
						t.Fatalf("first=%+v %v", p1, err)
					}
					p2, err := s.QueryEvents(ctx, frozen.QueryID, query.EventFilter{Limit: &limit, Before: &p1.Rows[0].Cursor})
					if err != nil || p2.Total != 2 || len(p2.Rows) != 1 || p1.Rows[0].RecordID == p2.Rows[0].RecordID {
						t.Fatalf("second=%+v %v", p2, err)
					}
					s.Release(frozen.QueryID)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				prepared, err := history.Open(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				run.StartedUTC = "2026-09-18T19:30:00Z"
				same, err := prepared.ApplyRollupImport(ctx, []history.DailyRollupWrite{roll}, history.KeepExisting, run, nil)
				if cErr := prepared.Close(); err != nil || cErr != nil || same.Rollups.Unchanged != 1 {
					t.Fatalf("repeat=%+v %v %v", same, err, cErr)
				}
				opts.By = aggregate.ByDay
				restart, err := portService(t).Summary(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				inspect(restart)
			}
		})
	}
}
