package integration_test

import (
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
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const portOverlapRequest = "INSERT INTO proxy_request_logs VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)"
const portOverlapRollup = "INSERT INTO usage_daily_rollups VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)"

type portOverlapSQL struct {
	q    string
	args []any
}

func portActualCCS(t *testing.T, root string, statements ...portOverlapSQL) string {
	t.Helper()
	path := filepath.Join(root, "cc-switch-synthetic.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"PRAGMA user_version=24",
		"CREATE TABLE proxy_request_logs(request_id TEXT, provider_id TEXT, app_type TEXT, model TEXT, request_model TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_creation_tokens INTEGER, total_cost_usd TEXT, status_code INTEGER, session_id TEXT, created_at INTEGER, data_source TEXT, input_token_semantics INTEGER)",
		"CREATE TABLE usage_daily_rollups(date TEXT, app_type TEXT, provider_id TEXT, model TEXT, request_model TEXT, pricing_model TEXT, request_count INTEGER, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_creation_tokens INTEGER, total_cost_usd TEXT, input_token_semantics INTEGER)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range statements {
		if _, err := db.Exec(s.q, s.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func portOverlapSession(id, app, name, source, session string, at time.Time, input, output int) portOverlapSQL {
	return portOverlapSQL{portOverlapRequest, []any{id, "p1", app, name, name, input, output, 0, 0, "0.5", 200, session, at.Unix(), source, 2}}
}

func portOverlapDaily(day, provider, name, requestModel string, requests, input, output int) portOverlapSQL {
	return portOverlapSQL{portOverlapRollup, []any{day, "claude", provider, name, requestModel, "", requests, input, output, 0, 0, "9.0", 2}}
}

func portOverlapImporter(t *testing.T, data string) (*ccsimport.Importer, *history.DB) {
	t.Helper()
	db, err := history.Open(context.Background(), filepath.Join(data, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return ccsimport.NewImporterWithClock(db, func() time.Time { return portFrozenClock }), db
}

func portOverlapPreview(t *testing.T, importer *ccsimport.Importer, path, zone string) ccsimport.ImportPreview {
	t.Helper()
	p, err := importer.Preview(context.Background(), path, ccsimport.PreviewOptions{SourceDayTimezone: zone, MaxSourceBytes: 2 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func portOverlapCommit(t *testing.T, importer *ccsimport.Importer, p ccsimport.ImportPreview) ccsimport.ImportReport {
	t.Helper()
	r, err := importer.Commit(context.Background(), p.PlanID, history.KeepExisting, true)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func portOverlapFactCount(ctx context.Context, db *history.DB) (uint64, error) {
	frozen, err := db.ReadSnapshot(ctx)
	if err != nil {
		return 0, err
	}
	defer frozen.Close()
	var n uint64
	err = frozen.ForEachRowBatchWindow(ctx, history.RowWindow{}, 16, func(rows []history.Row) error {
		n += uint64(len(rows))
		return nil
	})
	return n, err
}

func TestPortHistoryOverlapRollupIdentityUsesRequestModelAndProviderNotDisplayTimezone(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"request_model", "provider"} {
		t.Run(kind, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			data := filepath.Join(root, "owned")
			const day, name = "2026-07-10", "synthetic-overlap-model"
			first := portOverlapDaily(day, "p1", name, "model-a", 5, 500, 50)
			second := portOverlapDaily(day, "p1", name, "model-b", 7, 700, 70)
			if kind == "provider" {
				second = portOverlapDaily(day, "p2", name, "model-a", 7, 700, 70)
			}
			path := portActualCCS(t, root, first, second)
			im, db := portOverlapImporter(t, data)
			p := portOverlapPreview(t, im, path, "Asia/Shanghai")
			if p.RollupsTotal != 2 || p.RollupsNew != 2 {
				t.Fatalf("first preview did not recognize both legitimate rows: %+v", p)
			}
			if got := portOverlapCommit(t, im, p); got.RollupsSnapshotted != 2 {
				t.Fatalf("first commit=%+v", got)
			}
			again := portOverlapPreview(t, im, path, "UTC")
			if again.RollupsNew != 0 || again.RollupsUnchanged != 2 || again.RollupsConflicting != 0 {
				t.Fatalf("changing source timezone should not duplicate or replace same logical facts: %+v", again)
			}
			if got := portOverlapCommit(t, im, again); got.RollupsSnapshotted != 0 || got.RollupsConflicted != 0 {
				t.Fatalf("changed-zone repeating commit=%+v", got)
			}
			rollups, err := db.DailyRollups(ctx, nil)
			if err != nil || len(rollups) != 2 || rollups[0].SourceTZ != "UTC" || rollups[1].SourceTZ != "UTC" {
				t.Fatalf("same keys must adopt the new source timezone: %+v / %v", rollups, err)
			}
			opts := portReportOptions(data, []report.SourcePlan{})
			modelSummary := portPinnedGroupView(t, portService(t), opts, aggregate.ByModel)
			if len(modelSummary.Groups) != 2 || modelSummary.Groups[0].Requests != 12 || modelSummary.Totals.Requests != 12 || modelSummary.Totals.Tokens.Total().String() != "1320" {
				t.Fatalf("separate rows must join the same report group without double count: %+v", modelSummary)
			}
		})
	}
}

func TestPortHistoryOverlapUnknownRawAppsAndImportedOnlyFiltering(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 7, 11, 15, 0, 0, 0, time.UTC)
	for _, includeClaude := range []bool{false, true} {
		t.Run(fmt.Sprintf("claude=%t", includeClaude), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			data := filepath.Join(root, "owned")
			rows := []portOverlapSQL{portOverlapSession("g1", "gemini", "g-model", "gemini_session", "", at, 10, 1)}
			if includeClaude {
				rows = append(rows, portOverlapSession("session:z1", "claude", "claude-opus-5-5", "session_log", "s-z", at, 10, 1))
			}
			path := portActualCCS(t, root, rows...)
			im, db := portOverlapImporter(t, data)
			p := portOverlapPreview(t, im, path, "UTC")
			if !slices.Equal(p.UnsupportedApps, []ccsimport.UnsupportedApp{{App: "gemini", Count: 1}}) || p.RequestsSkippedOtherApp != 1 {
				t.Fatalf("raw unknown app must be reported but never imported: %+v", p)
			}
			want := uint64(0)
			if includeClaude {
				want = 1
			}
			result := portOverlapCommit(t, im, p)
			if n, err := portOverlapFactCount(ctx, db); err != nil || n != want || result.RequestsInserted != want {
				t.Fatalf("unknown app mutated visible history: n=%d result=%+v err=%v", n, result, err)
			}
			s := portService(t)
			opts := portReportOptions(data, []report.SourcePlan{})
			for _, agent := range []model.AgentKind{model.ClaudeCode, model.Codex} {
				opts.Agent = &agent
				byProject := portPinnedGroupView(t, s, opts, aggregate.ByProject)
				byModel := portPinnedGroupView(t, s, opts, aggregate.ByModel)
				if agent == model.Codex || !includeClaude {
					if byProject.Totals.Requests != 0 || byModel.Totals.Requests != 0 {
						t.Fatalf("other agent unexpectedly included similar imported facts: %+v; %+v", byProject, byModel)
					}
				} else if byProject.Totals.Requests != 1 || len(byProject.Groups) != 2 || byProject.Groups[0].Key != "(未知)" ||
					byModel.Totals.Requests != 1 || len(byModel.Groups) != 2 || byModel.Groups[0].Key != "anthropic/claudeopus55" {
					t.Fatalf("import-only facts need unknown project + canonical model with explicit agent: %+v; %+v", byProject, byModel)
				}
			}
		})
	}
}

func TestPortHistoryOverlapNativeAliasSurvivesSourceDisappearanceAndReopen(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	data, logs := filepath.Join(root, "owned"), filepath.Join(root, "claude")
	log := filepath.Join(logs, "projects", "p", "session.jsonl")
	portWrite(t, log, portClaudeLine("z1", 10, filepath.ToSlash(filepath.Join(root, "project"))))
	at := time.Date(2026, 7, 11, 15, 0, 0, 0, time.UTC)
	path := portActualCCS(t, root, portOverlapSession("session:z1", "claude", "claude-sonnet-4-5", "session_log", "s", at, 10, 1))
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: logs}})
	first := portService(t)
	r := portPinnedGroupView(t, first, opts, aggregate.ByModel)
	if r.Totals.Requests != 1 || r.Totals.Tokens.Total().String() != "11" {
		t.Fatalf("native source did not seed the baseline fact: %+v", r)
	}
	im, db := portOverlapImporter(t, data)
	p := portOverlapPreview(t, im, path, "Asia/Shanghai")
	if p.WouldInsert != 0 || p.OverlapUnresolved || portOverlapCommit(t, im, p).RequestsInserted != 0 {
		t.Fatalf("proven native identity not matched by CCS: %+v", p)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(log, filepath.Join(root, "retired-synthetic-log.fixture")); err != nil {
		t.Fatal(err)
	}
	im, db = portOverlapImporter(t, data)
	if count, err := portOverlapFactCount(ctx, db); err != nil || count != 1 {
		t.Fatalf("reopened persisted alias history: %d, %v", count, err)
	}
	after := portOverlapPreview(t, im, path, "Asia/Shanghai")
	if after.WouldInsert != 0 || after.OverlapUnresolved {
		t.Fatalf("reopened history without original source lost CCS de-duplication proof: %+v", after)
	}
	next := portService(t)
	summary := portPinnedGroupView(t, next, opts, aggregate.ByModel)
	page, err := next.QueryEvents(ctx, summary.QueryID, query.EventFilter{})
	if err != nil || summary.Totals.Requests != 1 || page.Total != 1 || len(page.Rows) != 1 ||
		!reflect.DeepEqual(summary.Totals.Tokens, r.Totals.Tokens) {
		t.Fatalf("recovered summary or event page duplicated/mutated the request: %+v / %+v / %v", summary, page, err)
	}
}

func TestPortHistoryOverlapRollupOnlyPartialDetailAndTimezoneRecovery(t *testing.T) {
	ctx := context.Background()
	const day = "2026-07-11"
	shanghai, utc := "Asia/Shanghai", "UTC"
	at := time.Date(2026, 7, 11, 1, 0, 0, 0, time.UTC)
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("ccs_detail=%t", partial), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			data, logs := filepath.Join(root, "owned"), filepath.Join(root, "claude")
			if err := os.MkdirAll(logs, 0700); err != nil {
				t.Fatal(err)
			}
			requests, input, output, physical := uint64(120), 1000000, 50000, uint64(0)
			rollupModel := "mimo-v2.5-pro"
			var rows []portOverlapSQL
			if partial {
				requests, input, output, physical = 3, 900, 90, 1
				rollupModel = "claude-opus-5-5"
				rows = append(rows, portOverlapSession("session:msg-1", "claude", "claude-opus-5.5", "session_log", "sess-1", at, 100, 10))
			}
			rows = append(rows, portOverlapDaily(day, "_session", rollupModel, "", int(requests), input, output))
			path := portActualCCS(t, root, rows...)
			im, db := portOverlapImporter(t, data)
			p := portOverlapPreview(t, im, path, shanghai)
			if r := portOverlapCommit(t, im, p); r.RollupsSnapshotted != 1 || r.RequestsInserted != physical {
				t.Fatalf("source rollup/detail install: %+v", r)
			}
			if n, err := portOverlapFactCount(ctx, db); err != nil || n != physical {
				t.Fatalf("rollup created fake physical facts: %d / %v", n, err)
			}
			s := portService(t)
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: logs}})
			opts.Timezone = &shanghai
			correct := portPinnedGroupView(t, s, opts, aggregate.ByDay)
			total := correct.Totals
			coverage := correct.RollupCoverage
			if total.Requests != requests || total.Tokens.Input.String() != fmt.Sprint(input) || total.Tokens.Output.String() != fmt.Sprint(output) ||
				total.UnknownPricing || total.UnknownReason != "" || !total.UnknownTokens.Total().IsZero() ||
				total.SourceCostUSD == nil || total.SourceCostUSD.String() != "9" ||
				len(correct.Groups) != 2 || correct.Groups[0].Key != day || correct.Groups[0].Requests != requests || len(correct.Sources) != 1 {
				t.Fatalf("source-only financial and daily report mismatch: %+v", correct)
			}
			if !partial && (coverage.RollupBuckets != 1 || coverage.CoveredBuckets != 0) {
				t.Fatalf("rollup-only source did not retain its distinct coverage class: %+v", coverage)
			}
			if partial && (coverage.CoveredBuckets != 1 || coverage.UnresolvedBuckets != 0 ||
				coverage.CoveredDetailTokens.Total().String() != "110" ||
				slices.ContainsFunc(correct.Warnings, func(s string) bool { return strings.Contains(s, "未纳入的汇总") })) {
				t.Fatalf("covered detail was counted as new or warning was invented: %+v", correct)
			}
			page, err := s.QueryEvents(ctx, correct.QueryID, query.EventFilter{})
			if err != nil || len(page.Rows) != int(physical)+1 || !slices.ContainsFunc(page.Rows, func(row query.EventRow) bool { return row.Rollup != nil }) {
				t.Fatalf("rollups must remain typed virtual drill rows: %+v / %v", page, err)
			}
			opts.Timezone = &utc
			changed := portPinnedGroupView(t, s, opts, aggregate.ByDay)
			if changed.Totals.Requests != physical || changed.RollupCoverage.TimezoneMismatch == nil {
				t.Fatalf("daily timezone mismatch did not retain detail with a recovery diagnostic: %+v", changed)
			}
			modelGroup := portPinnedGroupView(t, s, opts, aggregate.ByModel)
			if modelGroup.Totals.Requests != requests || modelGroup.Totals.Tokens.Total().String() != fmt.Sprint(input+output) {
				t.Fatalf("non-date grouped query should not re-slice coverage: %+v", modelGroup)
			}
		})
	}
}

func TestPortHistoryOverlapCodexCompactionIndependentOfCCSImportOrder(t *testing.T) {
	const raw = `{"type":"session_meta","payload":{"id":"synthetic-root","cwd":"C:/synthetic"}}
{"type":"turn_context","payload":{"model":"synthetic-model"}}
{"type":"token_usage_record","timestamp":"2026-07-17T15:59:00Z","payload":{"response_id":"synthetic-response","usage":{"input_tokens":26705,"output_tokens":491,"cached_input_tokens":12000,"cache_write_input_tokens":3000,"total_tokens":27196}}}
{"type":"event_msg","timestamp":"2026-07-17T16:00:00Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":0,"output_tokens":0,"total_tokens":99999}}}}
`
	ctx := context.Background()
	for _, first := range []bool{false, true} {
		t.Run(fmt.Sprintf("ccs_first=%t", first), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			data, logs := filepath.Join(root, "owned"), filepath.Join(root, "codex")
			portWrite(t, filepath.Join(logs, "rollout.jsonl"), raw)
			path := portActualCCS(t, root, portOverlapSQL{portOverlapRequest, []any{
				"codex_thread:synthetic-root:usage:synthetic-response", "p", "codex", "synthetic-model", "",
				11705, 491, 12000, 3000, "0", 200, "synthetic-root", 1784303940, "codex_session", 2,
			}})
			im, db := portOverlapImporter(t, data)
			runImport := func() {
				t.Helper()
				p := portOverlapPreview(t, im, path, "UTC")
				if p.RequestsSkippedOtherApp != 1 || portOverlapCommit(t, im, p).RequestsInserted != 0 {
					t.Fatalf("CCS must not write Codex facts: %+v", p)
				}
			}
			if first {
				runImport()
			}
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
			s := portService(t)
			base := portPinnedGroupView(t, s, opts, aggregate.ByModel)
			if base.Totals.Requests != 1 {
				t.Fatalf("native collector failed to recover the compaction fact: %+v", base)
			}
			if !first {
				runImport()
			}
			combined := portPinnedGroupView(t, s, opts, aggregate.ByModel)
			portAssertBuckets(t, combined.Totals.Tokens, portTokens(11705, 491, 3000, 12000))
			n, countErr := portOverlapFactCount(ctx, db)
			c, codexErr := db.EventCountOf(ctx, model.Codex)
			if combined.Totals.Requests != 1 || countErr != nil || codexErr != nil || n != 1 || c != 1 {
				t.Fatalf("compaction request did not survive CCS import exactly once: %+v: n=%d / %v, c=%d / %v", combined, n, countErr, c, codexErr)
			}
		})
	}
}
