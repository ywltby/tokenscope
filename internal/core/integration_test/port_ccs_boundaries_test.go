package integration_test

import (
	"fmt"
	"path/filepath"
	"strings"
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

const portCoverageOpus = "claude-opus-5-5"

func portCCSFixtureUpdate(t *testing.T, file, sql string, args ...any) {
	t.Helper()
	writer, err := sqliteengine.OpenReadWrite(file, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = writer.ExecContext(t.Context(), sql, args...)
	if closeErr := writer.Close(); err != nil || closeErr != nil {
		t.Fatalf("update synthetic fixture: %v, close: %v", err, closeErr)
	}
}

func portCCSCoveragePreview(t *testing.T, imp *ccsimport.Importer, root, src string) ccsimport.ImportPreview {
	t.Helper()
	p, err := imp.Preview(t.Context(), src, ccsimport.PreviewOptions{AcceptanceRoot: root, MaxSourceBytes: 2 << 20, SourceDayTimezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func portCCSCoverageCommit(t *testing.T, imp *ccsimport.Importer, p ccsimport.ImportPreview, policy history.RollupConflictPolicy) ccsimport.ImportReport {
	t.Helper()
	r, err := imp.Commit(t.Context(), p.PlanID, policy, true)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func portCCSCoverageHistory(t *testing.T, root string) *history.DB {
	t.Helper()
	h, err := history.Open(t.Context(), filepath.Join(root, "data", "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// ccs_rollup_coverage.rs: the read start, not preview completion or commit,
// is the trustworthy boundary even if a request arrives during preview.
func TestPortCCSCoverageUsesSourceFreezeTimeAcrossPreviewAndCommit(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	source := portNewCCSFeeSource(t, root, []portCCSFeeRow{{portFeeDay20, portCoverageOpus, "", 10, 1000, 0}})
	h := portCCSCoverageHistory(t, root)
	start := portRollupStamp(t, portFeeDay20+"T01:00:00Z")
	generated := start.Add(2 * time.Minute)
	calls := 0
	imp := ccsimport.NewImporterWithClock(h, func() time.Time {
		calls++
		if calls == 1 {
			return start
		}
		return generated
	})
	p := portCCSCoveragePreview(t, imp, root, source)
	if p.SnapshotStartedUTC != start.Format(time.RFC3339) || p.GeneratedAt != generated.Format(time.RFC3339) {
		t.Fatalf("wrong recorded read/preview times: %+v", p)
	}
	portCCSFeeDetailAt(t, root, "arrived-after-read", portCoverageOpus, p.GeneratedAt, 200)
	// Mutating a synthetic source after preview is deliberate. Commit must
	// consume the earlier staged data and must not silently reopen this DB.
	portCCSFixtureUpdate(t, source, `UPDATE usage_daily_rollups SET input_tokens=1200,request_count=11`)
	portCCSCoverageCommit(t, imp, p, history.KeepExisting)
	rows, err := h.DailyRollups(t.Context(), nil)
	if err != nil || len(rows) != 1 || rows[0].Tokens.Input != 1000 || rows[0].ImportAt == nil ||
		!rows[0].ImportAt.Equal(start) || !rows[0].BoundaryKnown {
		t.Fatalf("staged values or read boundary moved: %+v %v", rows, err)
	}
	s := portService(t)
	v := portCCSFeeView(t, s, portCCSFeeOptions(root))
	defer s.Release(v.QueryID)
	if v.Totals.Tokens.Input.String() != "1200" || v.Totals.Requests != 11 || v.RollupCoverage.CoveredBuckets != 1 || !v.RollupCoverage.CoveredDetailTokens.Total().IsZero() {
		t.Fatalf("detail at preview completion must not be swallowed by earlier read: %+v / %+v", v.Totals, v.RollupCoverage)
	}
}

func TestPortCCSCoverageRebindsOnlyChangedContentAndRepairsLegacyBoundary(t *testing.T) {
	for _, name := range []string{"trusted", "legacy_revision_1", "legacy_without_import_run"} {
		legacy, unlinked := name != "trusted", name == "legacy_without_import_run"
		t.Run(name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			source := portNewCCSFeeSource(t, root, []portCCSFeeRow{{portFeeDay20, portCoverageOpus, "1.5", 1, 1000, 0}})
			h := portCCSCoverageHistory(t, root)
			first := portRollupStamp(t, portFeeDay20+"T01:00:00Z")
			event, later := first.Add(time.Hour), first.Add(2*time.Hour)
			now := first
			imp := ccsimport.NewImporterWithClock(h, func() time.Time { return now })
			initial := portCCSCoverageCommit(t, imp, portCCSCoveragePreview(t, imp, root, source), history.KeepExisting)
			if initial.RollupsSnapshotted != 1 {
				t.Fatalf("initial snapshot: %+v", initial)
			}
			if unlinked {
				portCCSFixtureUpdate(t, filepath.Join(root, "data", "history.db"), `UPDATE ccs_daily_usage SET import_run_id=NULL`)
			} else if legacy {
				portCCSFixtureUpdate(t, filepath.Join(root, "data", "history.db"), `UPDATE import_runs SET import_revision=1 WHERE id=?`, initial.RunID)
			}
			portCCSFeeDetailAt(t, root, "between", portCoverageOpus, event.Format(time.RFC3339), 200)
			opts := portCCSFeeOptions(root)
			s := portService(t)
			before := portCCSFeeView(t, s, opts)
			s.Release(before.QueryID)
			generation, err := h.Generation(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			now = later
			same := portCCSCoveragePreview(t, imp, root, source)
			if same.RollupsUnchanged != 1 || same.RollupsNew != 0 {
				t.Fatalf("identical content preview: %+v", same)
			}
			committed := portCCSCoverageCommit(t, imp, same, history.TakeSource)
			wantGeneration := generation
			if legacy && !unlinked {
				// Frozen v0.11.0 confirms an old exact source fee once using
				// the import-run marker. This invalidates in-flight previews
				// without replacing the rollup or changing its old boundary.
				wantGeneration++
			}
			if committed.RollupsSnapshotted != 0 || committed.GenerationAfter != wantGeneration {
				t.Fatalf("identical content reimport mutated history: generation before %d, commit %+v", generation, committed)
			}
			rows, err := h.DailyRollups(t.Context(), nil)
			if err != nil || len(rows) != 1 || rows[0].BoundaryKnown == legacy ||
				unlinked && rows[0].ImportAt != nil || !unlinked && (rows[0].ImportAt == nil || !rows[0].ImportAt.Equal(first)) {
				t.Fatalf("identical reimport changed old boundary: %+v %v", rows, err)
			}
			v := portCCSFeeView(t, s, opts)
			s.Release(v.QueryID)
			want := "1200"
			if legacy {
				want = "1000"
			}
			if v.Totals.Tokens.Input.String() != want || before.Totals.Tokens.Input.String() != want ||
				(v.RollupCoverage.LegacyBoundary != nil) != legacy ||
				legacy && (before.RollupCoverage.LegacyBoundary == nil || *before.RollupCoverage.LegacyBoundary != *v.RollupCoverage.LegacyBoundary) {
				t.Fatalf("identical reimport changed report or old-boundary disclosure: %+v / %+v", v.Totals, v.RollupCoverage)
			}
			portCCSFixtureUpdate(t, source, `UPDATE usage_daily_rollups SET input_tokens=1200,request_count=2`)
			changed := portCCSCoveragePreview(t, imp, root, source)
			if changed.RollupsConflicting != 1 {
				t.Fatalf("changed content must require the source policy: %+v", changed)
			}
			portCCSCoverageCommit(t, imp, changed, history.TakeSource)
			rows, err = h.DailyRollups(t.Context(), nil)
			if err != nil || len(rows) != 1 || rows[0].ImportAt == nil || !rows[0].ImportAt.Equal(later) || !rows[0].BoundaryKnown {
				t.Fatalf("changed adopt-source reimport did not replace and rebind: %+v %v", rows, err)
			}
			v = portCCSFeeView(t, s, opts)
			defer s.Release(v.QueryID)
			if v.Totals.Tokens.Input.String() != "1200" || v.Totals.Requests != 2 || v.RollupCoverage.CoveredBuckets != 1 ||
				v.RollupCoverage.LegacyBoundary != nil || v.RollupCoverage.CoveredDetailTokens.Input.String() != "200" {
				t.Fatalf("more recent accepted source boundary must cover earlier detail once: %+v / %+v", v.Totals, v.RollupCoverage)
			}
		})
	}
}

func TestPortCCSCoverageUsesEarliestOfSeparateProviderSnapshots(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	source := portNewCCSFeeSource(t, root, []portCCSFeeRow{{portFeeDay20, portCoverageOpus, "", 1, 400, 0}})
	h := portCCSCoverageHistory(t, root)
	first := portRollupStamp(t, portFeeDay20+"T01:00:00Z")
	now := first
	imp := ccsimport.NewImporterWithClock(h, func() time.Time { return now })
	portCCSCoverageCommit(t, imp, portCCSCoveragePreview(t, imp, root, source), history.KeepExisting)
	between, later := first.Add(time.Hour), first.Add(2*time.Hour)
	now = later
	portCCSFixtureUpdate(t, source, `INSERT INTO usage_daily_rollups VALUES(?,'claude','p2',?,'',2,600,0,0,0,0,NULL)`, portFeeDay20, portCoverageOpus)
	portCCSCoverageCommit(t, imp, portCCSCoveragePreview(t, imp, root, source), history.KeepExisting)
	rows, err := h.DailyRollups(t.Context(), nil)
	if err != nil || len(rows) != 2 || rows[0].ImportAt == nil || rows[1].ImportAt == nil ||
		!rows[0].ImportAt.Equal(first) || !rows[1].ImportAt.Equal(later) {
		t.Fatalf("separate provider snapshot stamps: %+v %v", rows, err)
	}
	portCCSFeeDetailAt(t, root, "between", portCoverageOpus, between.Format(time.RFC3339), 100)
	s := portService(t)
	v := portCCSFeeView(t, s, portCCSFeeOptions(root))
	defer s.Release(v.QueryID)
	if v.Totals.Tokens.Input.String() != "1100" || v.Totals.Requests != 4 || v.RollupCoverage.CoveredBuckets != 1 ||
		!v.RollupCoverage.CoveredDetailTokens.Total().IsZero() || v.RollupCoverage.MultiBatchBoundary == nil ||
		!strings.Contains(*v.RollupCoverage.MultiBatchBoundary, "不同时刻导入的批次") {
		t.Fatalf("the later provider must not cover a middle request: %+v / %+v", v.Totals, v.RollupCoverage)
	}
}

func portInsertCCSCoverageRequest(t *testing.T, src, id, app, raw string, at time.Time, input uint64) {
	t.Helper()
	portCCSFixtureUpdate(t, src, `INSERT INTO proxy_request_logs VALUES(?,?,'p1',?,?,0,0,0,?,'proxy',2,NULL)`, id, app, raw, input, at.Unix())
}

func TestPortCCSCoverageRetainsEveryRequestAcrossRollupAndSnapshotDirections(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		rolledRequests, rolledInput int64
		detailsBefore, after        int
		wantRequests                uint64
		input, covered              string
		wantConflict, nativeAfter   bool
	}{
		{"all_three_snapshot_detail_rows_covered", 3, 500, 3, 0, 3, "500", "300", false, false},
		{"source_marked_request_after_snapshot_is_not_covered", 2, 1000, 0, 1, 3, "1200", "0", false, false},
		{"source_marked_old_and_new_are_split_at_snapshot", 3, 500, 3, 1, 4, "700", "300", false, false},
		{"old_ccs_and_new_native_in_same_bucket", 2, 1000, 1, 1, 3, "1200", "100", false, true},
		{"opposed_native_counts_and_tokens_keep_detail_only", 3, 500, 4, 0, 4, "400", "0", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			source := portNewCCSFeeSource(t, root, []portCCSFeeRow{{portFeeDay20, portCoverageOpus, "", tc.rolledRequests, tc.rolledInput, 0}})
			h := portCCSCoverageHistory(t, root)
			boundary := portRollupStamp(t, portFeeDay20+"T03:00:00Z")
			for i := range tc.detailsBefore {
				id, at := fmt.Sprintf("before-%d", i), boundary.Add(-time.Duration(i+1)*time.Minute)
				if tc.wantConflict {
					portCCSFeeDetailAt(t, root, id, portCoverageOpus, at.Format(time.RFC3339), 100)
				} else {
					portInsertCCSCoverageRequest(t, source, id, "claude", portCoverageOpus, at, 100)
				}
			}
			for i := range tc.after {
				// A future-dated source row models a detail timestamp after the
				// independently frozen rollup boundary in historical imports.
				id, at := fmt.Sprintf("after-%d", i), boundary.Add(time.Duration(i+1)*time.Minute)
				if tc.nativeAfter {
					portCCSFeeDetailAt(t, root, id, portCoverageOpus, at.Format(time.RFC3339), 200)
				} else {
					portInsertCCSCoverageRequest(t, source, id, "claude", portCoverageOpus, at, 200)
				}
			}
			imp := ccsimport.NewImporterWithClock(h, func() time.Time { return boundary })
			preview := portCCSCoveragePreview(t, imp, root, source)
			portCCSCoverageCommit(t, imp, preview, history.KeepExisting)
			opts := portCCSFeeOptions(root)
			if !tc.wantConflict && !tc.nativeAfter {
				opts.SourcePlans = []report.SourcePlan{}
			}
			s := portService(t)
			v := portCCSFeeView(t, s, opts)
			defer s.Release(v.QueryID)
			c := v.RollupCoverage
			if v.Totals.Tokens.Input.String() != tc.input || v.Totals.Requests != tc.wantRequests || c.CoveredDetailTokens.Input.String() != tc.covered {
				t.Fatalf("wrong adopted totals: %+v / %+v", v.Totals, c)
			}
			if tc.wantConflict {
				if c.CoveredBuckets != 0 || c.UnresolvedBuckets != 1 || c.DetailSelectedBuckets != 0 || len(c.ConflictKinds) != 1 || c.ConflictKinds[0] != "opposed_requests_tokens" || len(v.Warnings) != 0 {
					t.Fatalf("typed pricing conflict must not be a collection warning: %+v / %v", c, v.Warnings)
				}
			} else if c.CoveredBuckets != 1 || c.UnresolvedBuckets != 0 {
				t.Fatalf("covered bucket classification: %+v", c)
			}
			for _, w := range v.Warnings {
				if strings.Contains(w, "无法确认") {
					t.Fatalf("proved disjoint detail should not produce uncertainty warning: %v", v.Warnings)
				}
			}
			page, err := s.QueryEvents(t.Context(), v.QueryID, query.EventFilter{})
			if err != nil {
				t.Fatal(err)
			}
			details, rollups, covered := 0, 0, 0
			for _, row := range page.Rows {
				if row.Rollup != nil {
					rollups++
				} else {
					details++
					if row.CoveredByRollup != nil {
						covered++
					}
				}
			}
			wantRollup, wantCovered := 1, tc.detailsBefore
			if tc.wantConflict {
				wantRollup, wantCovered = 0, 0
			}
			if details != tc.detailsBefore+tc.after || rollups != wantRollup || covered != wantCovered {
				t.Fatalf("drill lost detail or marked the later request covered: %+v", page)
			}
		})
	}
}

func TestPortCCSCoverageSkipsCurrentCodexButPreservesHistoricalFacts(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	src := portNewCCSFeeSource(t, root, nil)
	when := portRollupStamp(t, portFeeDay20+"T01:00:00Z")
	portInsertCCSCoverageRequest(t, src, "codex-unsupported", "codex", "gpt-5.6-sol", when, 1000)
	portInsertCCSCoverageRequest(t, src, "claude-only", "claude", portCoverageOpus, when, 19)
	portCCSFixtureUpdate(t, src, `INSERT INTO usage_daily_rollups VALUES(?,'codex','p1','gpt-5.6-sol','',12,9000,0,0,0,0,NULL)`, portFeeDay20)
	h := portCCSCoverageHistory(t, root)
	imp := ccsimport.NewImporterWithClock(h, func() time.Time { return when })
	p := portCCSCoveragePreview(t, imp, root, src)
	if p.RequestsImportable != 1 || p.RequestsSkippedOtherApp != 1 || p.RollupsRejected != 1 {
		t.Fatalf("non-Claude source rows should never be staged: %+v", p)
	}
	committed := portCCSCoverageCommit(t, imp, p, history.KeepExisting)
	if n, err := h.EventCountOf(t.Context(), model.Codex); err != nil || n != 0 || committed.RequestsInserted != 1 || committed.RollupsSnapshotted != 0 {
		t.Fatalf("rejected source rows unexpectedly durable: %+v %d %v", committed, n, err)
	}
	write := func(key, session string, rank history.WritePrecedence) history.EventWrite {
		return history.EventWrite{EventKey: key, App: model.Codex, TS: when, ObservedAt: when, ModelRaw: "gpt-5.6-sol", ModelIdentity: "gpt56sol", SessionID: &session, Tokens: portTokens(100, 10, 0, 0),
			Precedence: rank, Aliases: []history.EventAlias{{App: model.Codex, Scheme: "codex-usage", Value: session + "|gpt-5.6-sol|100|10|0|0"}},
			Origins: []history.EventOrigin{{Kind: "ccs_request", Key: key, App: model.Codex, ParserRevision: 3}}}
	}
	ccs := write("ccs|codex|legacy-1", "s1", history.CcsImport)
	confirmed := write("native|codex|confirmed", "s1", history.NativeLog)
	hidden := write("ccs|codex|legacy-2", "s2", history.CcsImport)
	for _, row := range []history.EventWrite{ccs, confirmed, hidden} {
		if _, err := h.WriteCollected(t.Context(), []history.EventWrite{row}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := h.EventCountOf(t.Context(), model.Codex); err != nil || n != 2 {
		t.Fatalf("legacy Codex rows must physically retain the separately hidden fact, with confirmed alias counted once: n=%d %v", n, err)
	}
	app := model.Codex
	opts := portCCSFeeOptions(root)
	opts.Agent, opts.SourcePlans = &app, []report.SourcePlan{}
	s := portService(t)
	v := portCCSFeeView(t, s, opts)
	defer s.Release(v.QueryID)
	if v.Totals.Requests != 1 || v.Totals.Tokens.Input.String() != "100" {
		t.Fatalf("only the confirmed native Codex historical fact is visible: %+v", v.Totals)
	}
}

func TestPortCCSCoverageUsesDistinctDayModelBucketsAndOneGroupedTotal(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate=%t", split), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			rollups := []portCCSFeeRow{{portFeeDay20, portCoverageOpus, "", 10, 1000, 0}}
			if split {
				rollups = []portCCSFeeRow{{"2026-09-19", portCoverageOpus, "", 5, 500, 0}, {portFeeDay20, "claude-sonnet-4-5", "", 4, 400, 0}}
			}
			src := portNewCCSFeeSource(t, root, rollups)
			stamp := portRollupStamp(t, portFeeDay20+"T02:00:00Z")
			portInsertCCSCoverageRequest(t, src, "session:msg-1", "claude", portCoverageOpus, stamp, 100)
			h := portCCSCoverageHistory(t, root)
			imp := ccsimport.NewImporterWithClock(h, func() time.Time { return stamp.Add(time.Hour) })
			portCCSCoverageCommit(t, imp, portCCSCoveragePreview(t, imp, root, src), history.KeepExisting)
			opts := portCCSFeeOptions(root)
			opts.SourcePlans = []report.SourcePlan{}
			s := portService(t)
			for _, by := range []aggregate.GroupBy{aggregate.ByDay, aggregate.ByModel, aggregate.ByAgent, aggregate.ByProject} {
				opts.By = by
				v := portCCSFeeView(t, s, opts)
				s.Release(v.QueryID)
				// RollupBuckets counts pure buckets without any detail, not
				// those whose rollup replaces already-covered detail rows.
				cnt, covered := uint64(0), uint64(1)
				if split {
					cnt, covered = 2, 0
				}
				if v.Totals.Requests != 10 || v.Totals.Tokens.Input.String() != "1000" || v.RollupCoverage.UnresolvedBuckets != 0 ||
					v.RollupCoverage.RollupBuckets != cnt || v.RollupCoverage.CoveredBuckets != covered {
					t.Fatalf("%s: grouping changed selection: %+v / %+v", by, v.Totals, v.RollupCoverage)
				}
				if by == aggregate.ByDay {
					if split {
						if len(v.Groups) != 3 || v.Groups[0].Key != "2026-09-19" || v.Groups[0].Tokens.Input.String() != "500" ||
							v.Groups[1].Key != portFeeDay20 || v.Groups[1].Tokens.Input.String() != "500" {
							t.Fatalf("different days and models blocked or merged: %+v", v.Groups)
						}
					} else if len(v.Groups) != 2 || v.Groups[0].Key != portFeeDay20 || v.Groups[0].Tokens.Input.String() != "1000" || v.Groups[0].Requests != 10 {
						t.Fatalf("grouped view doubly counted covered detail: %+v", v.Groups)
					}
				}
			}
		})
	}
}
