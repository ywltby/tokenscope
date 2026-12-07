package integration_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortCCSDecimalRepairRetainsInterveningRequestThroughReportAndReimport(t *testing.T) {
	const day = "2026-11-12"
	const exact, rounded = "12144.004567890123456789", "12144.004567890124"
	root := testutil.RecycledTempDir(t)
	ctx := t.Context()
	source := portNewCCSFeeSource(t, root, []portCCSFeeRow{{day, portFeeOpus, exact, 10, 1000, 100}})
	portCCSFixtureUpdate(t, source, `UPDATE usage_daily_rollups SET cache_read_tokens=300,cache_creation_tokens=200,input_token_semantics=2`)
	beforeSource := goldenRead(t, source)
	boundary := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	now := boundary
	h, err := history.OpenWithClock(ctx, filepath.Join(root, "data", "history.db"), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	imp := ccsimport.NewImporterWithClock(h, func() time.Time { return now })
	preview := func() ccsimport.ImportPreview {
		t.Helper()
		p, err := imp.Preview(ctx, source, ccsimport.PreviewOptions{AcceptanceRoot: root, MaxSourceBytes: 2 << 20, SourceDayTimezone: "UTC"})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	commit := func(p ccsimport.ImportPreview) ccsimport.ImportReport {
		t.Helper()
		r, err := imp.Commit(ctx, p.PlanID, history.KeepExisting, false)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := commit(preview())
	if first.RollupsSnapshotted != 1 {
		t.Fatalf("first synthetic import: %+v", first)
	}
	historyPath := filepath.Join(root, "data", "history.db")
	portCCSFixtureUpdate(t, historyPath, `UPDATE import_runs SET import_revision=2 WHERE id=?`, first.RunID)
	portCCSFixtureUpdate(t, historyPath, `UPDATE ccs_daily_usage SET source_cost_usd=?,revision=7`, rounded)
	now = boundary.Add(time.Hour)
	if wrote, err := h.WriteCollected(ctx, []history.EventWrite{{
		EventKey: "synthetic-intervening", App: model.ClaudeCode, TS: now, ObservedAt: now,
		ModelRaw: portFeeOpus, ModelIdentity: modelid.IdentityKey(portFeeOpus),
		Tokens: portTokens(200, 20, 40, 60), Precedence: history.NativeLog,
	}}, nil); err != nil || wrote.Inserted != 1 {
		t.Fatalf("intervening native request: %+v, %v", wrote, err)
	}
	generation, err := h.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now = boundary.Add(2 * time.Hour)
	p := preview()
	if p.RollupsUnchanged != 1 || p.RollupsConflicting != 0 {
		t.Fatalf("legacy decimal must repair without a source replacement: %+v", p)
	}
	second := commit(p)
	if second.GenerationAfter != generation+1 {
		t.Fatalf("precision repair must invalidate the query generation exactly once: %+v, before=%d", second, generation)
	}
	verifyStored := func() {
		t.Helper()
		owned, err := sqliteengine.OpenReadOnly(historyPath, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer owned.Close()
		var cost, started string
		var runID, revision int64
		if err = owned.QueryRowContext(ctx, `SELECT c.source_cost_usd,c.import_run_id,c.revision,i.started_utc
FROM ccs_daily_usage c JOIN import_runs i ON i.id=c.import_run_id`).Scan(&cost, &runID, &revision, &started); err != nil {
			t.Fatal(err)
		}
		if cost != exact || runID != first.RunID || revision != 7 || started != boundary.Format(time.RFC3339) {
			t.Fatalf("repair moved original snapshot: cost=%s run=%d revision=%d start=%s", cost, runID, revision, started)
		}
	}
	verifyStored()
	service := portService(t)
	opts := portReportOptions(filepath.Join(root, "data"), []report.SourcePlan{})
	opts.AcceptanceRoot, opts.AsOf = root, now
	opts.Range.From, opts.Range.To = new(day), new(day)
	v, err := service.Summary(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	service.Release(v.QueryID)
	if v.Totals.Requests != 11 || v.Totals.Tokens.Input.String() != "1200" ||
		v.Totals.Tokens.Output.String() != "120" || v.Totals.Tokens.CacheWrite.String() != "240" ||
		v.Totals.Tokens.CacheRead.String() != "360" || v.Totals.SourceCostUSD == nil ||
		v.Totals.SourceCostUSD.String() != exact || !v.RollupCoverage.CoveredDetailTokens.Total().IsZero() {
		t.Fatalf("decimal repair swallowed intervening request or rounded the source amount: %+v / %+v", v.Totals, v.RollupCoverage)
	}
	third := commit(preview())
	if third.GenerationAfter != second.GenerationAfter || third.RollupsSnapshotted != 0 || third.RollupsConflicted != 0 {
		t.Fatalf("third import was not idempotent: second=%+v third=%+v", second, third)
	}
	verifyStored()
	if !bytes.Equal(beforeSource, goldenRead(t, source)) {
		t.Fatal("read-only decimal reimport modified the synthetic CCS source")
	}
}

func TestPortCCSDecimalSubnormalAndNewExactCost(t *testing.T) {
	for _, f := range []struct {
		name, raw string
		request   bool
	}{
		{"legacy-subnormal", "1e-309", false}, {"ultratiny-request-and-rollup", "5.000000000000000001e-324", true}, {"adjacent-exact-conflict", "1", false},
	} {
		t.Run(f.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			ctx := t.Context()
			src, dbPath := filepath.Join(root, "synthetic-ccs.db"), filepath.Join(root, "history.db")
			source, err := sqliteengine.OpenReadWrite(src, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			const schema = `PRAGMA user_version=20;
CREATE TABLE proxy_request_logs(request_id TEXT,app_type TEXT,provider_id TEXT,model TEXT,
input_tokens INTEGER,output_tokens INTEGER,cache_read_tokens INTEGER,cache_creation_tokens INTEGER,
created_at INTEGER,data_source TEXT,input_token_semantics INTEGER,total_cost_usd TEXT);
CREATE TABLE usage_daily_rollups(date TEXT,app_type TEXT,provider_id TEXT,model TEXT,
request_count INTEGER,input_tokens INTEGER,output_tokens INTEGER,cache_read_tokens INTEGER,
cache_creation_tokens INTEGER,input_token_semantics INTEGER,total_cost_usd TEXT);`
			if _, err = source.ExecContext(ctx, schema); err != nil {
				source.Close()
				t.Fatal(err)
			}
			if _, err = source.ExecContext(ctx, `INSERT INTO usage_daily_rollups VALUES('2026-11-12','claude','synthetic','claude-opus-4-7',10,1000,100,300,200,2,?)`, f.raw); err != nil {
				source.Close()
				t.Fatal(err)
			}
			if f.request {
				if _, err = source.ExecContext(ctx, `INSERT INTO proxy_request_logs VALUES('1','claude','synthetic','claude-opus-4-7',10,2,0,0,1794481200,'proxy',2,?)`, f.raw); err != nil {
					source.Close()
					t.Fatal(err)
				}
			}
			if err = source.Close(); err != nil {
				t.Fatal(err)
			}
			before := goldenRead(t, src)
			now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }
			h, err := history.OpenWithClock(ctx, dbPath, clock)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			i := ccsimport.NewImporterWithClock(h, clock)
			preview := func() ccsimport.ImportPreview {
				t.Helper()
				p, err := i.Preview(ctx, src, ccsimport.PreviewOptions{AcceptanceRoot: root, MaxSourceBytes: 2 << 20, SourceDayTimezone: "UTC"})
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			commit := func(p ccsimport.ImportPreview) ccsimport.ImportReport {
				t.Helper()
				out, err := i.Commit(ctx, p.PlanID, history.KeepExisting, false)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			initial := commit(preview())
			if initial.RollupsSnapshotted != 1 || (f.request && initial.RequestsInserted != 1) {
				t.Fatalf("initial import %+v", initial)
			}
			legacy := f.raw
			switch f.name {
			case "legacy-subnormal":
				// The Rust v0.10.2 f64 Display retained a fixed-point spelling.
				legacy = "0." + strings.Repeat("0", 308) + "1"
				seed, err := sqliteengine.OpenReadWrite(dbPath, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = seed.ExecContext(ctx, `UPDATE import_runs SET started_utc='2026-11-12T10:00:00Z',import_revision=2 WHERE id=?`, initial.RunID); err != nil {
					seed.Close()
					t.Fatal(err)
				}
				if _, err = seed.ExecContext(ctx, `UPDATE ccs_daily_usage SET source_cost_usd=?,revision=7`, legacy); err != nil {
					seed.Close()
					t.Fatal(err)
				}
				if err = seed.Close(); err != nil {
					t.Fatal(err)
				}
				p := preview()
				if p.RollupsUnchanged != 1 || p.RollupsConflicting != 0 {
					t.Fatalf("old subnormal preview %+v", p)
				}
				out := commit(p)
				again := commit(preview())
				if out.GenerationAfter != initial.GenerationAfter+1 || again.GenerationAfter != out.GenerationAfter {
					t.Fatalf("old float precision confirmation wasn't exactly once: %d %d %d", initial.GenerationAfter, out.GenerationAfter, again.GenerationAfter)
				}
			case "adjacent-exact-conflict":
				w, err := sqliteengine.OpenReadWrite(src, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = w.ExecContext(ctx, `UPDATE usage_daily_rollups SET total_cost_usd='1.00000000000000000001'`); err != nil {
					w.Close()
					t.Fatal(err)
				}
				if err = w.Close(); err != nil {
					t.Fatal(err)
				}
				before = goldenRead(t, src)
				p := preview()
				if p.RollupsConflicting != 1 || p.RollupsUnchanged != 0 || commit(p).RollupsConflicted != 1 {
					t.Fatalf("new exact change misclassified: %+v", p)
				}
			}
			owned, err := sqliteengine.OpenReadOnly(dbPath, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer owned.Close()
			var stored string
			var runID, revision int64
			if err = owned.QueryRowContext(ctx, `SELECT source_cost_usd,import_run_id,revision FROM ccs_daily_usage`).Scan(&stored, &runID, &revision); err != nil {
				t.Fatal(err)
			}
			if stored != legacy || runID != initial.RunID || (f.name == "legacy-subnormal" && revision != 7) {
				t.Fatalf("old stored evidence changed %q %d %d", stored, runID, revision)
			}
			if f.request {
				if err = owned.QueryRowContext(ctx, `SELECT source_cost_usd FROM event_origins`).Scan(&stored); err != nil || stored != f.raw {
					t.Fatalf("tiny CCS request fee %q %v", stored, err)
				}
			}
			decoded, err := h.DailyRollups(ctx, nil)
			if err != nil || len(decoded) != 1 || decoded[0].SourceCostUSD == nil || decoded[0].SourceCostUSD.String() != f.raw {
				t.Fatalf("public daily money %+v %v", decoded, err)
			}
			if !bytes.Equal(before, goldenRead(t, src)) {
				t.Fatal("CCS source bytes changed")
			}
			if _, err = os.Stat(src + "-shm"); !os.IsNotExist(err) {
				t.Fatalf("unexpected CCS SHM %v", err)
			}
		})
	}
}
