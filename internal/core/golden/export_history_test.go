package golden

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestGoldenHistoryCannotBypassNativeWitnessByChangingKeyPrefix(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "history.db")
	db, err := history.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 1, 8, 30, 0, 0, time.UTC)
	e := model.UsageEvent{Agent: model.ClaudeCode, TS: at, Model: "synthetic", SourcePath: filepath.Join(root, "input", "synthetic.jsonl"), SessionID: "a", RecordID: "b", InputTokens: 3}
	raw := e.NativeSourceKey()
	orig := history.EventOrigin{Kind: "native_file", Key: raw, App: e.Agent, ParserRevision: history.ParserRevision}
	event := history.EventWrite{EventKey: raw, App: e.Agent, TS: at, ObservedAt: at, ModelRaw: e.Model, ModelIdentity: e.Model, Tokens: e.TokenCounts(), Precedence: history.NativeLog, Origins: []history.EventOrigin{orig}}
	if _, err := db.WriteCollected(ctx, []history.EventWrite{event}, nil); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	want := e
	want.SourcePath = WorkspaceMarker + "/input/synthetic.jsonl"
	w := make(nativeWitnesses)
	if err = w.add(e, want); err != nil {
		t.Fatal(err)
	}
	if _, err = exportHistory(ctx, path, "", w); err != nil {
		t.Fatalf("golden control: %v", err)
	}
	t.Run("usage primary key", func(t *testing.T) {
		rewriteFixtureKey(t, path, "UPDATE usage_events SET event_key = ?", strings.Replace(raw, "native|", "tampered|", 1))
		if _, err := exportHistory(ctx, path, "", w); err == nil {
			t.Fatal("native event key was accepted after changing its namespace")
		}
	})
	t.Run("declared native origin", func(t *testing.T) {
		rewriteFixtureKey(t, path, "UPDATE usage_events SET event_key = ?", raw)
		rewriteFixtureKey(t, path, "UPDATE event_origins SET origin_key = ?", strings.Replace(raw, "native|", "tampered|", 1))
		if _, err := exportHistory(ctx, path, "", w); err == nil {
			t.Fatal("native origin key was accepted after changing its namespace")
		}
	})
}

func rewriteFixtureKey(t *testing.T, path, statement, key string) {
	t.Helper()
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(statement, key)
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("tamper synthetic sqlite: %v, %v", err, closeErr)
	}
}
