package integration_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// Model a prior successful registration, even when v1 discarded a valid
// observation or kept an obsolete copy proof. The files have not changed
// since that registration, so normal collection must invalidate it once.
func claudeV1Checkpoint(t *testing.T, dir, path string) {
	t.Helper()
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sqliteengine.OpenReadWrite(filepath.Join(dir, "history.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	fp := fmt.Sprintf("%d:%d", stat.Size(), stat.ModTime().UnixMilli())
	got, err := db.ExecContext(t.Context(), `UPDATE source_files SET context_revision=replace(context_revision,'|claude-settings-v6','|claude-terminal-v1'),
		fingerprint=?,size_bytes=?,mtime_ms=? WHERE app='claude-code'`, fp, stat.Size(), stat.ModTime().UnixMilli())
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("checkpoint: %v / %v", err, closeErr)
	}
	if n, err := got.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("registered %d rows: %v", n, err)
	}
}

func TestClaudeTerminalRecoverStaleCopyOnUpgrade(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	opts := claudeWinnerOptions(t, root, "owned")
	path := filepath.Join(root, "logs", "a.jsonl")
	a, b := regroupLine("a", 0), regroupLine("b", 0)
	portWrite(t, path, a+b)
	s := portService(t)
	checkClaudeWinner(t, s, opts, "seed", "a", "C:/a")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// All prior links are still on disk. The last A observation has
	// the same payload and no UUID, so it no longer proves a copy of B.
	portWrite(t, path, a+b+strings.Replace(a, `"uuid":"step0",`, "", 1))
	claudeV1Checkpoint(t, opts.DataDir, path)
	for pass := range 3 {
		s = portService(t)
		opts.Refresh = pass == 2
		summary, err := s.Summary(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		s.Release(summary.QueryID)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if summary.Totals.Requests != 2 || summary.Totals.Tokens.Total().String() != "20" || summary.Totals.CostUSD.String() != "0.000026" || len(summary.Warnings) > 0 {
			t.Errorf("pass %d: %d requests / %s tokens / %v", pass, summary.Totals.Requests, summary.Totals.Tokens.Total(), summary.Warnings)
		}
	}
}

func TestClaudeTerminalPlaceholderNeverHidesWritableUsage(t *testing.T) {
	parent := testutil.RecycledTempDir(t)
	for _, mode := range []string{"cold", "reverse", "warm", "v1"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(parent, mode)
			opts := claudeWinnerOptions(t, root, "owned")
			path := filepath.Join(root, "logs", "a.jsonl")
			good := claudeWinnerLine("a", "C:/a", 9, false)
			bad := strings.NewReplacer("claude-sonnet-4-5", "-", "15:00:00Z", "15:00:01Z", "C:/a", "C:/bad").Replace(good)
			body := good + bad
			if mode == "reverse" {
				body = bad + good
			}
			if mode == "warm" || mode == "v1" {
				seed := good
				if mode == "v1" {
					seed = "{}\n"
				}
				portWrite(t, path, seed)
				s := portService(t)
				h, err := s.Summary(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				s.Release(h.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			portWrite(t, path, body)
			if mode == "v1" {
				claudeV1Checkpoint(t, opts.DataDir, path)
			}
			s := portService(t)
			for pass := range 5 {
				if pass == 2 {
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					s = portService(t)
				}
				if pass == 4 {
					portWrite(t, path, good)
				}
				opts.Refresh = pass == 3
				h, err := s.Summary(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				page, err := s.QueryEvents(t.Context(), h.QueryID, query.EventFilter{})
				s.Release(h.QueryID)
				rejected := strings.Contains(strings.Join(h.Warnings, " "), "事件字段不合法")
				if err != nil || h.Totals.Requests != 1 || h.Totals.Tokens.Total().String() != "10" || h.Totals.CostUSD.String() != "0.000011" ||
					len(page.Rows) != 1 || page.Rows[0].Model != "claude-sonnet-4-5" || page.Rows[0].Project != "C:/a" ||
					page.Rows[0].Input.String() != "9" || page.Rows[0].Output.String() != "1" || rejected != (pass != 4) {
					t.Errorf("pass %d: got %d requests, %s tokens, %v, %v / %v", pass, h.Totals.Requests, h.Totals.Tokens.Total(), page.Rows, h.Warnings, err)
				}
			}
		})
	}
}
