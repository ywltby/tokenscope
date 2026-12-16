//go:build windows

package report

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// The detached WAL test covers WAL writers. Check the same retry path for the
// main and rollback-journal handles with a separate retained PERSIST journal.
func TestZCodeRetriesMainAndJournalWritersOnNextQuery(t *testing.T) {
	for _, tc := range []struct{ name, suffix string }{{"main", ""}, {"journal", "-journal"}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := testutil.RecycledTempDir(t)
			dir := filepath.Join(root, "source")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "db.sqlite")
			ddl, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata", "fixtures", "zcode", "ledger.sql"))
			if err != nil {
				t.Fatal(err)
			}
			conn, err := sqlite3.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(conn.Exec("PRAGMA journal_mode=PERSIST;"+string(ddl)), conn.Close()); err != nil {
				t.Fatal(err)
			}
			svc := NewService(ServiceConfig{})
			defer svc.Close()
			app := model.ZCode
			opts := SummaryOptions{DataDir: filepath.Join(root, "state"), Agent: &app, SourcePlans: []SourcePlan{{Agent: app, Root: path}}}
			summary := func(wantRequests uint64, wantTokens string, wantBusy bool) {
				t.Helper()
				query, err := svc.QueryBegin(ctx, opts, false)
				if err != nil {
					t.Fatal(err)
				}
				defer svc.Release(query.QueryID)
				report, err := svc.QuerySummary(ctx, query.QueryID)
				if err != nil || report.Totals.Requests != wantRequests || report.Totals.Tokens.Total().String() != wantTokens {
					t.Fatalf("got %+v err=%v; want %d requests and %s tokens", report.Totals, err, wantRequests, wantTokens)
				}
				gotBusy := slices.ContainsFunc(report.ZCodeDiagnostics, func(f SourceFault) bool {
					return f.Kind == FaultZCodeBusy
				})
				if gotBusy != wantBusy || (!wantBusy && len(report.ZCodeDiagnostics) != 0) {
					t.Fatalf("want busy=%t after guarded read, got %+v", wantBusy, report.ZCodeDiagnostics)
				}
			}
			func() {
				writer, err := os.OpenFile(path+tc.suffix, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
				}()
				summary(0, "0", true)
			}()
			summary(2, "1143", false)
		})
	}
}
