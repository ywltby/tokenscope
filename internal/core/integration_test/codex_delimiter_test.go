package integration_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestCodexResponseDelimiterColdAndMovedV1Replay(t *testing.T) {
	ctx := t.Context()
	parent := testutil.RecycledTempDir(t)
	at := time.Date(2026, 7, 17, 15, 2, 0, 0, time.UTC)
	first := codexPortUsage{input: 100, output: 5, read: 20, write: 10, total: 105}
	second := codexPortUsage{input: 400, output: 3, total: 403}
	call := func(ts time.Time, thread, response string, u codexPortUsage) string {
		lines := append(codexPortStart(ts, thread, "m"), codexPortRecord(ts, thread, "same", response, u), codexPortCount(ts, u, u))
		return string(codexPortJSONL(t, lines))
	}
	a, b := call(at, "a", "b|c", first), call(at.Add(time.Minute), "a|b", "c", second)
	for _, tc := range []struct{ name, seed string }{
		{"cold", ""}, {"v1-response", a}, {"v1-thread", b},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(parent, tc.name)
			data := filepath.Join(root, "data")
			opts := func(dir string) report.SummaryOptions {
				return portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: filepath.Join(root, dir)}})
			}
			var saved query.EventRow
			if tc.seed != "" {
				portWrite(t, filepath.Join(root, "original", "rollout-first.jsonl"), tc.seed)
				s := portService(t)
				r, err := s.Summary(ctx, opts("original"))
				if err != nil {
					t.Fatal(err)
				}
				p, err := s.QueryEvents(ctx, r.QueryID, query.EventFilter{})
				s.Release(r.QueryID)
				if err != nil || len(p.Rows) != 1 {
					t.Fatalf("seed %v / %v", p, err)
				}
				saved = p.Rows[0]
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				db, err := sqliteengine.OpenReadWrite(filepath.Join(data, "history.db"), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.ExecContext(ctx, "UPDATE event_aliases SET identity_value='codex|1|a|b|c' WHERE identity_scheme='codex-response'")
				if closeErr := db.Close(); err != nil || closeErr != nil {
					t.Fatalf("seed old alias: %v / %v", err, closeErr)
				}
			}
			o := opts("archived")
			portWrite(t, filepath.Join(root, "archived", "rollout-new.jsonl"), a+b)
			for pass := range 3 {
				o.Refresh = pass == 2
				s := portService(t)
				r, err := s.Summary(ctx, o)
				if err != nil {
					t.Fatal(err)
				}
				p, err := s.QueryEvents(ctx, r.QueryID, query.EventFilter{})
				s.Release(r.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				if err != nil || len(p.Rows) != 2 || r.Totals.Requests != 2 || r.Totals.Tokens.Total().String() != "508" ||
					p.Rows[0].SessionID != "a|b" || p.Rows[0].RecordID != "c" || p.Rows[1].SessionID != "a" || p.Rows[1].RecordID != "b|c" {
					t.Fatalf("pass %d: %v, %s tokens / %v", pass, p.Rows, r.Totals.Tokens.Total(), err)
				}
				for _, r := range p.Rows {
					if saved.SessionID == r.SessionID && saved.RowID != r.RowID {
						t.Fatal("moved v1 response lost its row")
					}
				}
			}
		})
	}
}
