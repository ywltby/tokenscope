package report

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestChangingCodexFileRetriesWithoutUserWarning(t *testing.T) {
	ctx := t.Context()
	root := testutil.RecycledTempDir(t)
	sessions := filepath.Join(root, "sessions")
	if err := os.Mkdir(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessions, "rollout-active.jsonl")
	const first = `{"timestamp":"2026-07-17T15:50:00Z","type":"session_meta","payload":{"id":"active","cwd":"C:/work"}}
{"timestamp":"2026-07-17T15:58:00Z","type":"turn_context","payload":{"model":"test","cwd":"C:/work"}}
{"timestamp":"2026-07-17T15:59:00Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":10,"total_tokens":20}}}}
`
	const next = `{"timestamp":"2026-07-17T16:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":25,"output_tokens":5,"total_tokens":30}}}}
`
	if err := os.WriteFile(path, []byte(first), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := history.Open(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	opts := SummaryOptions{SourcePlans: []SourcePlan{{Agent: model.Codex, Root: sessions}}}
	// Append after parsing, before the second stat. No sleeps or racing writers.
	reads := 0
	changing := func(p string, row discovery.ResolvedRoot, root string) fileStamp {
		reads++
		if reads == 2 {
			if err := os.WriteFile(path, []byte(first+next), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return stampFile(p, row, root)
	}
	for i, stamp := range []func(string, discovery.ResolvedRoot, string) fileStamp{changing, stampFile, stampFile} {
		s, err := collectWithFileStamps(ctx, db, opts, pricing.LoadOutcome{}, time.Now(), stamp)
		if err != nil {
			t.Fatal(err)
		}
		if s.RetryRequired != (i == 0) || len(s.Warnings) != 0 || s.Changed != (i < 2) {
			t.Fatalf("round %d: retry=%t changed=%t warnings=%v", i, s.RetryRequired, s.Changed, s.Warnings)
		}
		files, err := db.SourceFiles(ctx)
		if err != nil || len(files) != min(i, 1) {
			t.Fatalf("round %d: checkpoints=%v err=%v", i, files, err)
		}
		n, err := db.EventCountOf(ctx, model.Codex)
		if err != nil || int(n) != min(i+1, 2) {
			t.Fatalf("round %d: requests=%d err=%v", i, n, err)
		}
	}

	// A real open failure must still reach the user and keep existing usage.
	opts.Refresh = true
	unavailable := func(p string, row discovery.ResolvedRoot, root string) fileStamp {
		before := stampFile(p, row, root)
		if before.valid {
			if err := os.Rename(p, p+".closed"); err != nil {
				t.Fatal(err)
			}
		}
		return before
	}
	s, err := collectWithFileStamps(ctx, db, opts, pricing.LoadOutcome{}, time.Now(), unavailable)
	if err != nil || !s.RetryRequired || s.Changed || len(s.Warnings) != 1 || s.Warnings[0].Agent != model.Codex {
		t.Fatalf("read failure should still be reported: %+v err=%v", s, err)
	}
}
