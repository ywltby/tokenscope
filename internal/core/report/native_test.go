package report

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestClaudeCopyNativeAliasesSurviveMovedReplayWithoutCopyEvidence(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	db, err := history.Open(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := model.UsageEvent{TS: time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC), Agent: model.ClaudeCode,
		Model: "sample", SessionID: "s-a", RecordID: "same-msg", SourcePath: filepath.Join(root, "initial", "a.jsonl"),
		InputTokens: 10, OutputTokens: 2, CacheWriteTokens: 3, CacheReadTokens: 4,
		ClaudeCopy: &model.ClaudeCopyEvidence{RequestID: "synthetic-req", UUID: "synthetic-uuid"}}
	b := a
	b.SessionID, b.SourcePath = "s-b", filepath.Join(root, "initial", "b.jsonl")
	initial := buildNativeBatch([]model.UsageEvent{a, b})
	if len(initial.Writes) != 1 || len(initial.Writes[0].Origins) != 2 || len(initial.Writes[0].Aliases) != 3 {
		t.Fatalf("initial batch=%+v", initial)
	}
	for _, session := range []string{"s-a", "s-b"} {
		found := false
		for _, alias := range initial.Writes[0].Aliases {
			found = found || alias.App == model.ClaudeCode && alias.Scheme == "claude-message" && alias.Value == session+"|same-msg"
		}
		if !found {
			t.Fatalf("missing native alias for %s: %v", session, initial.Writes[0].Aliases)
		}
	}
	if _, err := db.WriteCollected(ctx, initial.Writes, nil); err != nil {
		t.Fatal(err)
	}
	b.SourcePath = filepath.Join(root, "archived", "moved.jsonl")
	b.ClaudeCopy = nil
	replay := buildNativeBatch([]model.UsageEvent{b})
	if summary, err := db.WriteCollected(ctx, replay.Writes, nil); err != nil || summary.Inserted != 0 {
		t.Fatalf("moved, evidence-free replay inserted another request: %+v, %v", summary, err)
	}
	s, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var facts uint64
	var tokens model.BigTokenCounts
	if err := s.ForEachRowBatchWindow(ctx, history.RowWindow{}, 8, func(rows []history.Row) error {
		for _, r := range rows {
			parsed, err := r.TokensParsed()
			if err != nil {
				return err
			}
			facts++
			tokens = tokens.AddCounts(parsed)
			if r.IdentityRevision != 1 {
				t.Errorf("identity revision changed to %d", r.IdentityRevision)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if facts != 1 || tokens.Total().String() != "19" {
		t.Fatalf("got %d facts, %s tokens", facts, tokens.Total())
	}
}

func TestWorkBuddyRejectsInvalidTerminalBeforeRanking(t *testing.T) {
	for _, app := range []model.AgentKind{model.WorkBuddy, model.WorkBuddyAI} {
		good := model.UsageEvent{Agent: app, TS: time.Unix(123, 0), SessionID: "s", RecordID: "r", Model: "hy3", SourcePath: "A", InputTokens: 10}
		bad := good
		bad.TS, bad.Model, bad.SourcePath = time.Unix(124, 0), "-", "B"
		batch := buildNativeBatch([]model.UsageEvent{good, bad})
		files := []history.SourceFileRecord{
			{Key: history.SourceFileKey{App: app, Path: "a"}, Fingerprint: "good"},
			{Key: history.SourceFileKey{App: app, Path: "b"}, Fingerprint: "bad"},
		}
		if len(batch.Writes) != 1 || batch.Writes[0].ModelRaw != "hy3" || batch.Rejected[app] != 1 ||
			!batch.retryRejected(files) || files[0].Fingerprint != "good" || files[1].Fingerprint != "" {
			t.Fatalf("%s: batch %+v, files %+v", app, batch, files)
		}
	}
}

func TestCodexInvalidCandidateRejectedBeforeStrongDedup(t *testing.T) {
	bad := model.UsageEvent{Agent: model.Codex, TS: time.Unix(123, 0), SessionID: "s", RecordID: "r", Model: "-", SourcePath: "A", InputTokens: 100,
		CodexResponse: &model.CodexResponseIdentity{ThreadID: "s", ResponseID: "r"}}
	good := bad
	good.TS, good.Model, good.SourcePath = time.Unix(124, 0), "gpt-5", "B"
	batch := buildNativeBatch([]model.UsageEvent{bad, good})
	if len(batch.Writes) != 1 || batch.Writes[0].ModelRaw != "gpt-5" || batch.Rejected[model.Codex] != 1 {
		t.Fatalf("invalid observation won: %+v", batch)
	}
	files := []history.SourceFileRecord{
		{Key: history.SourceFileKey{App: model.Codex, Path: "a"}, Fingerprint: "bad"},
		{Key: history.SourceFileKey{App: model.Codex, Path: "b"}, Fingerprint: "good"},
	}
	if !batch.retryRejected(files) || files[0].Fingerprint != "" || files[1].Fingerprint != "good" {
		t.Fatalf("wrong retry registrations: %+v", files)
	}
}

func TestCodeBuddyRequestReplayUsesStableKey(t *testing.T) {
	a := model.UsageEvent{Agent: model.CodeBuddyCLI, TS: time.Unix(100, 0), SessionID: "s", RecordID: `["step","m",1]`, Model: "a", InputTokens: 4, SourcePath: "file"}
	b := a
	b.Model, b.Line, a.Line = "b", 10, 2
	step2 := a
	step2.RecordID = `["step","m",2]`
	want := a
	if b.NativeSourceKey() > a.NativeSourceKey() {
		want = b
	}
	for _, order := range [][]model.UsageEvent{{a, b, step2}, {step2, b, a}} {
		batch := buildNativeBatch(order)
		if len(batch.Writes) != 2 || len(batch.Dropped) != 1 || batch.Dropped[0].Count != 1 {
			t.Fatalf("batch: %+v", batch)
		}
		for _, w := range batch.Writes {
			if *w.RecordID == a.RecordID && w.EventKey != want.NativeSourceKey() {
				t.Fatalf("tie winner %q, want %q", w.EventKey, want.NativeSourceKey())
			}
		}
	}
}
