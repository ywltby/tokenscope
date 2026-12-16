package report

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/source/zcode"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const zcodeRepairDDL = `CREATE TABLE model_usage (id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER, status TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER);`

func updateRepairFixture(t *testing.T, path, statement string) {
	t.Helper()
	db, err := sqliteengine.OpenReadWrite(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), statement)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("fixture: %v / %v", err, closeErr)
	}
}

func repairSummary(t *testing.T, opts SummaryOptions) SummaryReport {
	t.Helper()
	s := NewService(ServiceConfig{})
	defer s.Close()
	summary, err := s.Summary(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	s.Release(summary.QueryID)
	return summary
}

func TestZCodeModelPlaceholderKeepsCompletedRequest(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "source.db")
	updateRepairFixture(t, path, zcodeRepairDDL+`INSERT INTO model_usage VALUES('r','s','-',1700000000123,'completed',100,0,0,0),('pending','s','-',1700000000123,'running',200,0,0,0)`)
	opts := SummaryOptions{DataDir: filepath.Join(root, "owned"), SourcePlans: []SourcePlan{{Agent: model.ZCode, Root: path}}}
	for round := range 3 {
		got := repairSummary(t, opts)
		if got.Totals.Requests != 1 || got.Totals.Tokens.Total().String() != "100" || got.Totals.TotalCostUSD != nil {
			t.Fatalf("round %d got %d / %s, expected 1 / 100 with unknown price: %+v, %v", round, got.Totals.Requests, got.Totals.Tokens.Total().String(), got.Totals, got.Warnings)
		}
	}
}

func TestZCodeNullableSessionRoundTripAndCorrection(t *testing.T) {
	for _, tc := range []struct {
		before, after string
		input         int
		want          string
		conflict      bool
	}{
		{"''", "NULL", 1, "15", true},
		{"NULL", "''", 1, "15", true},
		{"''", "NULL", 12, "15", true},
		{"NULL", "''", 12, "15", true},
		{"''", "''", 1, "4", false},
		{"NULL", "NULL", 1, "4", false},
		{"'NULL'", "NULL", 1, "15", true},
	} {
		t.Run(fmt.Sprintf("%s-to-%s-%d", tc.before, tc.after, tc.input), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			path := filepath.Join(root, "source.db")
			updateRepairFixture(t, path, zcodeRepairDDL+fmt.Sprintf(`INSERT INTO model_usage VALUES('r',%s,'example',1700000000123,'completed',12,3,0,0)`, tc.before))
			opts := SummaryOptions{DataDir: filepath.Join(root, "owned"), SourcePlans: []SourcePlan{{Agent: model.ZCode, Root: path}}}
			historyPath := filepath.Join(opts.DataDir, "history.db")
			for round := range 5 {
				if round == 2 {
					updateRepairFixture(t, path, fmt.Sprintf(`UPDATE model_usage SET session_id=%s,input_tokens=%d`, tc.after, tc.input))
				}
				opts.Refresh = round == 4
				got := repairSummary(t, opts)
				db, err := sqliteengine.OpenReadOnly(historyPath, 0)
				if err != nil {
					t.Fatal(err)
				}
				var session string
				err = db.QueryRowContext(t.Context(), "SELECT quote(session_id) FROM usage_events WHERE record_id='r'").Scan(&session)
				if closeErr := db.Close(); err != nil || closeErr != nil {
					t.Fatalf("read %v / %v", err, closeErr)
				}
				want := "15"
				if round >= 2 {
					want = tc.want
				}
				conflict := false
				for _, fault := range got.ZCodeDiagnostics {
					if fault.Kind == FaultZCodeConflict {
						conflict = true
					}
				}
				if session != tc.before || got.Totals.Requests != 1 || got.Totals.Tokens.Total().String() != want || conflict != (round >= 2 && tc.conflict) {
					t.Errorf("round %d session %s want %s, %d / %s want 1 / %s, conflict=%t diagnostics=%v", round, session, tc.before, got.Totals.Requests, got.Totals.Tokens.Total().String(), want, conflict, got.ZCodeDiagnostics)
				}
			}
		})
	}
}

func TestZCodeLedgerUpgradeRechecksEvenMatchingDigest(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "source.db")
	updateRepairFixture(t, path, zcodeRepairDDL+`INSERT INTO model_usage VALUES('r','s','-',1700000000123,'completed',100,0,0,0)`)
	opts := SummaryOptions{DataDir: filepath.Join(root, "owned"), SourcePlans: []SourcePlan{{Agent: model.ZCode, Root: path}}}
	ctx := t.Context()
	read, err := zcode.Read(ctx, path, "", zcode.MaxRoundEvents, zcode.MaxRoundBytes)
	if err != nil {
		t.Fatal(err)
	}
	historyPath := filepath.Join(opts.DataDir, "history.db")
	db, err := history.Open(ctx, historyPath)
	if err != nil {
		t.Fatal(err)
	}
	key := history.SourceFileKey{App: model.ZCode, Root: normalizePathKey(path), Path: normalizePathKey(path)}
	gen, err := db.Generation(ctx)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	// Simulate v2 success without a write. Deliberately give the old
	// checkpoint a matching digest to isolate private revision invalidation.
	err = db.TouchSourceFile(ctx, history.SourceFileRecord{Key: key, Fingerprint: *read.ContentSHA256, ContextRevision: fmt.Sprintf("zcode-ledger-v2|history:%d", gen)})
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("old checkpoint: %v / %v", err, closeErr)
	}
	var observations uint64
	for round := range 3 {
		got := repairSummary(t, opts)
		if got.Totals.Requests != 1 || got.Totals.Tokens.Total().String() != "100" || len(got.Warnings) != 0 {
			t.Fatalf("round %d old checkpoint skipped placeholder: %+v / %v", round, got.Totals, got.Warnings)
		}
		db, err := history.Open(ctx, historyPath)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := db.SourceFile(ctx, key)
		if closeErr := db.Close(); err != nil || closeErr != nil || stored.Fingerprint != *read.ContentSHA256 || !strings.HasPrefix(stored.ContextRevision, zcode.ParseRevision+"|history:") {
			t.Fatalf("registered %+v / %v / %v", stored, err, closeErr)
		}
		if round == 2 && stored.Observations != observations {
			t.Errorf("stable ledger re-adjudicated: %d -> %d", observations, stored.Observations)
		}
		observations = stored.Observations
	}
}

func TestZCodeNullableSessionAcrossLedgers(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	owner, other := filepath.Join(root, "a.db"), filepath.Join(root, "z.db")
	updateRepairFixture(t, owner, zcodeRepairDDL+`INSERT INTO model_usage VALUES('r',NULL,'m',1700000000123,'completed',12,3,0,0)`)
	updateRepairFixture(t, other, zcodeRepairDDL+`INSERT INTO model_usage VALUES('r','','m',1700000000123,'completed',12,3,0,0)`)
	opts := SummaryOptions{DataDir: filepath.Join(root, "owned"), SourcePlans: []SourcePlan{{Agent: model.ZCode, Root: other}, {Agent: model.ZCode, Root: owner}}}
	for round := range 4 {
		if round == 2 {
			updateRepairFixture(t, owner, `UPDATE model_usage SET input_tokens=1`)
		}
		opts.Refresh = round == 3
		got := repairSummary(t, opts)
		want := "15"
		if round >= 2 {
			want = "4"
		}
		if got.Totals.Requests != 1 || got.Totals.Tokens.Total().String() != want || len(got.ZCodeDiagnostics) != 1 || got.ZCodeDiagnostics[0].Path != other || got.ZCodeDiagnostics[0].Kind != FaultZCodeConflict {
			t.Fatalf("round %d want 1 / %s and one mirror conflict, got %+v / %v", round, want, got.Totals, got.ZCodeDiagnostics)
		}
	}
}

func TestZCodeLegacyCollapsedSessionNeedsIndependentEvidence(t *testing.T) {
	for _, session := range []string{"NULL", "''"} {
		t.Run(session, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			path := filepath.Join(root, "source.db")
			updateRepairFixture(t, path, zcodeRepairDDL+`INSERT INTO model_usage VALUES('r','','example',1700000000123,'completed',12,3,0,0)`)
			opts := SummaryOptions{DataDir: filepath.Join(root, "owned"), SourcePlans: []SourcePlan{{Agent: model.ZCode, Root: path}}}
			if got := repairSummary(t, opts); got.Totals.Requests != 1 {
				t.Fatal(got.Totals)
			}
			historyPath := filepath.Join(opts.DataDir, "history.db")
			// v2 stored an empty session as SQL NULL. No project or other
			// session evidence survived the original transaction.
			updateRepairFixture(t, historyPath, `UPDATE usage_events SET session_id=NULL; UPDATE source_files SET context_revision='zcode-ledger-v2|history:1';`)
			updateRepairFixture(t, path, fmt.Sprintf(`UPDATE model_usage SET session_id=%s,input_tokens=1`, session))
			for round := range 2 {
				got := repairSummary(t, opts)
				if got.Totals.Tokens.Total().String() != "15" || !strings.Contains(strings.Join(got.Warnings, " "), "会话") {
					t.Errorf("round %d old session silently inferred from changed values: %+v / %v", round, got.Totals, got.Warnings)
				}
			}
		})
	}
}

func TestZCodeLegacyEmptySessionRecoveredFromStoredProject(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "source.db")
	updateRepairFixture(t, path, zcodeRepairDDL+`CREATE TABLE session(id TEXT PRIMARY KEY,directory TEXT);
	INSERT INTO session VALUES('','C:/known');
	INSERT INTO model_usage VALUES('r','','example',1700000000123,'completed',12,3,0,0);`)
	opts := SummaryOptions{DataDir: filepath.Join(root, "owned"), SourcePlans: []SourcePlan{{Agent: model.ZCode, Root: path}}}
	if got := repairSummary(t, opts); got.Totals.Requests != 1 {
		t.Fatal(got.Totals)
	}
	historyPath := filepath.Join(opts.DataDir, "history.db")
	// In the old reader a successful session join was possible only for
	// SQL text. An empty value with that proof can be restored independently.
	updateRepairFixture(t, historyPath, `UPDATE usage_events SET session_id=NULL; UPDATE source_files SET context_revision='zcode-ledger-v2|history:1';`)
	got := repairSummary(t, opts)
	db, err := sqliteengine.OpenReadOnly(historyPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	var session, project string
	err = db.QueryRowContext(t.Context(), "SELECT quote(session_id),project_key FROM usage_events WHERE record_id='r'").Scan(&session, &project)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("read %v / %v", err, closeErr)
	}
	if session != "''" || project != "C:/known" || got.Totals.Requests != 1 || got.Totals.Tokens.Total().String() != "15" || len(got.ZCodeDiagnostics) > 0 {
		t.Errorf("unrecovered session %s / %q: %+v / %v", session, project, got.Totals, got.ZCodeDiagnostics)
	}
	if backups, err := filepath.Glob(historyPath + ".correction-backup-*"); err != nil || len(backups) != 1 {
		t.Errorf("backups %v / %v", backups, err)
	}
	updateRepairFixture(t, path, `UPDATE model_usage SET input_tokens=1`)
	if got := repairSummary(t, opts); got.Totals.Tokens.Total().String() != "4" {
		t.Fatalf("same owner update after recovery: %+v", got)
	}
}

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
