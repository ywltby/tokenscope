package integration_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestCodexMixedResponsesAcrossScans(t *testing.T) {
	parent := testutil.RecycledTempDir(t)
	ctx := t.Context()
	at := time.Date(2026, 7, 17, 15, 2, 0, 0, time.UTC)
	next := at.Add(time.Second)
	u := codexPortUsage{input: 100, output: 5, read: 20, write: 10, total: 105}
	prefix := append(codexPortStart(at, "child", "modelA"),
		codexPortRecord(at, "parent", "first", "r1", u),
		codexPortMakeLine(at, "event_msg", map[string]any{"type": "token_count", "info": nil, "rate_limits": map[string]any{}}),
		codexPortMakeLine(next, "event_msg", map[string]any{"type": "thread_settings_applied", "thread_settings": map[string]any{"model": "modelB"}}))
	for _, tc := range []struct {
		name, thread, response  string
		checkpoint, transferred bool
	}{
		{"no-response", "child", "", false, false},
		{"no-thread", "", "r2", false, false},
		{"v1-missed", "child", "", true, false},
		{"v1-transferred", "", "r2", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(parent, tc.name)
			source, data := filepath.Join(root, "sessions"), filepath.Join(root, "owned")
			path := filepath.Join(source, "rollout-mixed.jsonl")
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: source}})
			if tc.checkpoint {
				portWrite(t, path, string(codexPortJSONL(t, prefix)))
				s := portService(t)
				got, err := s.Summary(ctx, opts)
				if err != nil || got.Totals.Requests != 1 {
					t.Fatalf("seed: %+v / %v", got.Totals, err)
				}
				s.Release(got.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			lines := append(prefix, codexPortRecord(next, tc.thread, "second", tc.response, u), codexPortCount(next, u, u))
			portWrite(t, path, string(codexPortJSONL(t, lines)))
			if tc.checkpoint {
				fi, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				db, err := sqliteengine.OpenReadWrite(filepath.Join(data, "history.db"), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				fp := fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixMilli())
				_, err = db.ExecContext(ctx, `UPDATE source_files SET fingerprint=?,size_bytes=?,mtime_ms=?,context_revision='7|codex-quota-v1' WHERE app='codex'`, fp, fi.Size(), fi.ModTime().UnixMilli())
				if err == nil && tc.transferred {
					// A previous repair may already have put this count origin
					// on the parent. It belongs to the independent weak call.
					count := codexPortWeakSeed(path, "child", "modelB", 6, next, u)
					_, err = db.ExecContext(ctx, `INSERT INTO event_origins(event_id,origin_kind,origin_key,app,parser_revision) VALUES(1,'native_file',?,'codex',?)`, count.EventKey, history.ParserRevision)
				}
				if closeErr := db.Close(); err != nil || closeErr != nil {
					t.Fatalf("seed old checkpoint: %v / %v", err, closeErr)
				}
			}
			for pass := range 3 {
				s := portService(t)
				opts.Refresh = pass == 2
				got, err := s.Summary(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				page, err := s.QueryEvents(ctx, got.QueryID, query.EventFilter{})
				s.Release(got.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				if err != nil || got.Totals.Requests != 2 || len(page.Rows) != 2 || len(got.Warnings) != 0 {
					t.Fatalf("pass %d: %d requests, %s tokens: %v / %v", pass, got.Totals.Requests, got.Totals.Tokens.Total(), got.Warnings, err)
				}
				portAssertBuckets(t, got.Totals.Tokens, model.TokenCounts{Input: 140, Output: 10, CacheRead: 40, CacheWrite: 20})
				child, parent := page.Rows[0], page.Rows[1]
				if child.SessionID != "child" || child.Model != "modelB" || child.RecordID != "" || parent.SessionID != "parent" || parent.RecordID != "r1" || parent.Model != "modelA" {
					t.Fatalf("wrong owners: %+v", page.Rows)
				}
			}
			backups, err := filepath.Glob(filepath.Join(data, "history.db.correction-backup-*"))
			if err != nil || tc.transferred && len(backups) != 1 || !tc.transferred && len(backups) != 0 {
				t.Fatalf("backups=%v / %v", backups, err)
			}
		})
	}
}

func TestCodexPlaceholderAcrossScans(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	at := time.Date(2026, 7, 17, 15, 2, 0, 0, time.UTC)
	u := codexPortUsage{input: 100, output: 5, read: 20, write: 10, total: 105}
	for _, modelName := range []string{"gpt-5", "-", "unknown"} {
		t.Run(modelName, func(t *testing.T) {
			dir := filepath.Join(root, modelName)
			logs, data := filepath.Join(dir, "sessions"), filepath.Join(dir, "owned")
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: logs}})
			portWrite(t, filepath.Join(data, "pricing.toml"), "[[model]]\nprefix='unknown'\ninput=1\noutput=2\ncache_read=1\ncache_write=1\n[[model]]\nprefix='(unknown)'\ninput=1\noutput=2\ncache_read=1\ncache_write=1\n")
			lines := append(codexPortStart(at, "s", modelName),
				codexPortMakeLine(at, "event_msg", map[string]any{"type": "thread_settings_applied", "thread_settings": map[string]any{"model": "-"}}),
				codexPortCount(at, u, u))
			portWrite(t, filepath.Join(logs, "rollout-model.jsonl"), string(codexPortJSONL(t, lines)))
			want := modelName
			if want == "-" {
				want = "(unknown)"
			}
			for pass := range 3 {
				s := portService(t)
				opts.Refresh = pass == 2
				h, err := s.Summary(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				page, err := s.QueryEvents(t.Context(), h.QueryID, query.EventFilter{})
				s.Release(h.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				if err != nil || h.Totals.Requests != 1 || h.Totals.Tokens.Total().String() != "105" || len(page.Rows) != 1 ||
					page.Rows[0].Model != want || modelName == "-" && page.Rows[0].CostUSD != nil ||
					modelName == "unknown" && (page.Rows[0].CostUSD == nil || page.Rows[0].CostUSD.String() != "0.00011") ||
					strings.Contains(strings.Join(h.Warnings, " "), "字段不合法") {
					t.Errorf("pass %d: %v / %v / %v", pass, page.Rows, h.Warnings, err)
				}
			}
		})
	}
}
