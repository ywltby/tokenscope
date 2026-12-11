package report

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestZCodeCollectionReadsMutableRequestsAndPinsPriorResults(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "usage.sqlite")
	exec := func(sql string) {
		t.Helper()
		db, err := sqliteengine.OpenReadWrite(path, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(sql)
		if closeErr := db.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE model_usage (id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER, status TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER);
INSERT INTO model_usage VALUES('a','s','sample',1700000000123,'completed',1000,100,300,200),('b','s','sample',1700000000123,'running',1000,100,300,200),('c','s',NULL,1700000000123,'error',40,3,0,0);`)
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	ctx := context.Background()
	opts := SummaryOptions{DataDir: filepath.Join(root, "state"), SourcePlans: []SourcePlan{{Agent: model.ZCode, Root: path}}}
	if err := os.Mkdir(opts.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opts.DataDir, "pricing.toml"), []byte(
		"[[model]]\nprefix='sample'\ninput=1\noutput=2\ncache_read=3\ncache_write=4\n[[model]]\nprefix='unknown'\ninput=5\noutput=5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	summary := func(requests uint64, total string) string {
		t.Helper()
		h, err := svc.QueryBegin(ctx, opts, false)
		if err != nil {
			t.Fatal(err)
		}
		s, err := svc.QuerySummary(ctx, h.QueryID)
		if err != nil || s.Totals.Requests != requests || s.Totals.Tokens.Total().String() != total {
			t.Fatalf("want %d / %s: %+v (%v), warnings=%v", requests, total, s.Totals, err, s.Warnings)
		}
		return h.QueryID
	}
	first := summary(2, "1143")
	page, err := svc.QueryEvents(ctx, first, query.EventFilter{})
	if err != nil || len(page.Rows) != 2 {
		t.Fatalf("ZCode request details: %+v, %v", page, err)
	}
	for _, row := range page.Rows {
		switch row.RecordID {
		case "a":
			if row.CostUSD == nil || row.CostUSD.String() != "0.0024" {
				t.Fatalf("cached input and output rates: %+v", row)
			}
		case "c":
			if row.Model != model.UnknownModel || row.CostUSD != nil {
				t.Fatalf("missing model priced as a known model: %+v", row)
			}
		default:
			t.Fatalf("unexpected request: %+v", row)
		}
	}
	exec("UPDATE model_usage SET status='completed' WHERE id='b'")
	summary(3, "2243")
	exec("UPDATE model_usage SET input_tokens=950 WHERE id='a'")
	summary(3, "2193")
	summary(3, "2193")
	previous, err := svc.QuerySummary(ctx, first)
	if err != nil || previous.Totals.Tokens.Total().String() != "1143" {
		t.Fatalf("old query changed: %+v %v", previous.Totals, err)
	}
}

func TestZCodeUnchangedReplicaRechecksAfterOwnerCorrection(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	owner, replica := filepath.Join(root, "a-owner.db"), filepath.Join(root, "b-replica.db")
	ctx := t.Context()
	exec := func(path, sql string) {
		t.Helper()
		db, err := sqliteengine.OpenReadWrite(path, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.ExecContext(ctx, sql)
		if closeErr := db.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{owner, replica} {
		exec(path, `CREATE TABLE model_usage (id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER, status TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER);
INSERT INTO model_usage VALUES('a','s','sample',1700000000123,'completed',100,0,0,0);`)
	}
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	app := model.ZCode
	opts := SummaryOptions{DataDir: filepath.Join(root, "state"), Agent: &app}
	collect := func(want string, conflict bool, paths ...string) {
		t.Helper()
		opts.SourcePlans = nil
		for _, path := range paths {
			opts.SourcePlans = append(opts.SourcePlans, SourcePlan{Agent: app, Root: path})
		}
		h, err := svc.QueryBegin(ctx, opts, false)
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Release(h.QueryID)
		result, err := svc.QuerySummary(ctx, h.QueryID)
		if err != nil || result.Totals.Requests != 1 || result.Totals.Tokens.Total().String() != want {
			t.Fatalf("want one request / %s tokens: %+v %v", want, result.Totals, err)
		}
		gotConflict := false
		for _, fault := range result.ZCodeDiagnostics {
			if fault.Kind == FaultZCodeConflict && fault.Path == replica {
				gotConflict = true
			}
		}
		if gotConflict != conflict {
			t.Fatalf("replica conflict = %t, want %t: %+v", gotConflict, conflict, result.ZCodeDiagnostics)
		}
	}
	collect("100", false, owner, replica)
	collect("100", false, replica) // retain a matching fingerprint for the old copy
	exec(owner, "UPDATE model_usage SET input_tokens=90 WHERE id='a'")
	collect("90", false, owner)
	collect("90", true, replica) // ordinary query, not a forced rescan
}
