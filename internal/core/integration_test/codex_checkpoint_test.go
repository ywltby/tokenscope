package integration_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func codexFileProof(info os.FileInfo, body []byte) string {
	stamp := fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixMilli())
	if ns := info.ModTime().Nanosecond() % 1_000_000; ns != 0 {
		stamp += fmt.Sprintf(".%d", ns)
	}
	return fmt.Sprintf("%s:%x", stamp, sha256.Sum256(body))
}

// The two usage lines and both of their native source keys stay identical.
// Only the line separating them changes. Neither a matching path nor a
// matching timestamp can show that the old count belonged to the response.
func TestCodexQuotaCannotEraseRewrittenTurn(t *testing.T) {
	ctx := t.Context()
	parent := testutil.RecycledTempDir(t)
	at := time.Date(2026, 7, 17, 15, 2, 0, 0, time.UTC)
	u := codexPortUsage{input: 100, output: 5, read: 20, write: 10, total: 105}
	head := codexPortJSONL(t, append(codexPortStart(at, "s", "m"), codexPortRecord(at, "s", "ctx", "r1", u)))
	last := codexPortJSONL(t, []codexPortLine{codexPortCount(at.Add(time.Second), u, u)})
	rollout := func(boundary codexPortLine) string {
		middle := strings.TrimSuffix(string(codexPortJSONL(t, []codexPortLine{boundary})), "\n")
		return fmt.Sprintf("%s%-260s\n%s", head, middle, last)
	}
	turn := rollout(codexPortMakeLine(at, "turn_context", map[string]any{"turn_id": "turn2", "model": "m", "cwd": codexPortProject}))
	quota := rollout(codexPortMakeLine(at, "event_msg", map[string]any{"type": "token_count", "info": nil, "rate_limits": map[string]any{}}))
	if len(turn) != len(quota) {
		t.Fatal("fixture must preserve file size")
	}
	for _, tc := range []struct {
		name        string
		delta       time.Duration
		legacyStamp bool
	}{
		{"same-time", 0, false},
		{"same-millisecond", 800 * time.Microsecond, false},
		{"legacy-no-digest", 0, true},
		{"changed-time", time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(parent, tc.name)
			source, data := filepath.Join(root, "sessions"), filepath.Join(root, "data")
			path := filepath.Join(source, "rollout-boundary.jsonl")
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.Codex, Root: source}})
			write := func(text string, ts time.Time) os.FileInfo {
				t.Helper()
				portWrite(t, path, text)
				if err := os.Chtimes(path, ts, ts); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(path)
				if err != nil || !info.ModTime().Equal(ts) {
					t.Fatalf("timestamp %v / %v", info, err)
				}
				return info
			}
			check := func(phase string, ambiguous bool, expected string) {
				t.Helper()
				s := portService(t)
				r, err := s.Summary(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				s.Release(r.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				warn := strings.Contains(strings.Join(r.Warnings, " "), "额度通知")
				if r.Totals.Requests != 2 || r.Totals.Tokens.Total().String() != "210" || warn != ambiguous {
					t.Errorf("%s: %d requests, %s tokens, warnings %v", phase, r.Totals.Requests, r.Totals.Tokens.Total(), r.Warnings)
				}
				files := portAGRegistrations(t, data)
				if len(files) != 1 || files[0].Fingerprint != expected || (files[0].Diagnostic != nil) != ambiguous ||
					ambiguous && *files[0].Diagnostic != history.CodexQuotaDiagnostic {
					t.Errorf("%s: unexpected source proof or diagnostic %+v", phase, files)
				}
			}
			original := write(turn, at)
			check("independent turn", false, codexFileProof(original, []byte(turn)))
			db, err := sqliteengine.OpenReadWrite(filepath.Join(data, "history.db"), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			// A digest-bearing registration and a real stamp-only v7 one
			// must both reject this rewrite.
			if tc.legacyStamp {
				stamp := fmt.Sprintf("%d:%d", original.Size(), original.ModTime().UnixMilli())
				_, err = db.ExecContext(ctx, "UPDATE source_files SET context_revision='7|',fingerprint=? WHERE app='codex'", stamp)
			} else {
				_, err = db.ExecContext(ctx, "UPDATE source_files SET context_revision='7|' WHERE app='codex'")
			}
			if closeErr := db.Close(); err != nil || closeErr != nil {
				t.Fatalf("checkpoint: %v / %v", err, closeErr)
			}
			rewritten := write(quota, at.Add(tc.delta))
			for _, phase := range []string{"upgrade", "reopen", "forced", "after force"} {
				opts.Refresh = phase == "forced"
				check(phase, true, codexFileProof(rewritten, []byte(quota)))
			}
			restored := write(turn, at.Add(5*time.Second))
			check("turn restored", false, codexFileProof(restored, []byte(turn)))
			if backups, err := filepath.Glob(filepath.Join(data, "history.db.correction-backup-*")); err != nil || len(backups) != 0 {
				t.Errorf("unproven repair attempted: %v / %v", backups, err)
			}
		})
	}
}
