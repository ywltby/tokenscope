package history

import (
	"database/sql"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestProvenCopyCorrectionVacuumPreservesPreMergeFacts(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	ts := time.Unix(5, 27).UTC()
	a := EventWrite{EventKey: "a", App: model.ClaudeCode, TS: ts, ObservedAt: ts, ModelRaw: "claude", ModelIdentity: "claude", Tokens: model.TokenCounts{Input: 81}, Precedence: NativeLog}
	b := a
	b.EventKey = "b"
	copyProof := EventAlias{App: a.App, Scheme: "claude-copy", Value: "copy-proof"}
	b.Aliases = []EventAlias{copyProof}
	if _, err := db.WriteCollected(ctx, []EventWrite{a, b}, nil); err != nil {
		t.Fatal(err)
	}
	a.Aliases = []EventAlias{copyProof}
	got, err := db.WriteCollected(ctx, []EventWrite{a}, nil)
	if err != nil || got.Merged != 1 {
		t.Fatalf("correction %+v: %v", got, err)
	}
	backups, err := filepath.Glob(filepath.Join(filepath.Dir(db.path), "history.db.correction-backup-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("correction backup(s) %v: %v", backups, err)
	}
	u := url.URL{Path: filepath.ToSlash(backups[0])}
	backup, err := driver.Open("file:" + u.EscapedPath() + "?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	original := sqlcgen.New(backup)
	live := sqlcgen.New(db.reader)
	for _, key := range []string{"a", "b"} {
		if _, err := original.FindEventByKey(ctx, key); err != nil {
			t.Fatalf("backup missing original %s: %v", key, err)
		}
	}
	if _, err := live.FindEventByKey(ctx, "b"); err != sql.ErrNoRows {
		t.Fatalf("backup completed after correction or correction did not apply: %v", err)
	}
	if id, err := live.FindEventByAlias(ctx, sqlcgen.FindEventByAliasParams{App: string(a.App), Scheme: copyProof.Scheme, Value: copyProof.Value}); err != nil || id != 1 {
		t.Fatalf("alias was not transferred: %d %v", id, err)
	}
}

func TestCollectedFactAndSourceRegistrationCommitTogether(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	now := time.Unix(5, 27).UTC()
	w := EventWrite{EventKey: "collected", App: model.ClaudeCode, TS: now, ObservedAt: now, ModelRaw: "test", ModelIdentity: "test", Tokens: model.TokenCounts{Input: 3}, Precedence: NativeLog}
	file := SourceFileRecord{Key: SourceFileKey{App: w.App, Root: "synthetic/root", Path: "synthetic/root/one.jsonl"}, Fingerprint: "first"}
	bad := file
	bad.Key.App = "invalid"
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, []SourceFileRecord{file, bad}); err == nil {
		t.Fatal("invalid registration committed a partial batch")
	}
	events := sqlcgen.New(db.reader)
	if _, err := events.FindEventByKey(ctx, w.EventKey); err != sql.ErrNoRows {
		t.Fatalf("rejected batch left a fact: %v", err)
	}
	if _, err := db.SourceFile(ctx, file.Key); err != sql.ErrNoRows {
		t.Fatalf("rejected batch left a registration: %v", err)
	}
	if _, err := db.WriteCollectedWithRegistrations(ctx, []EventWrite{w}, nil, []SourceFileRecord{file}); err != nil {
		t.Fatal(err)
	}
	if _, err := events.FindEventByKey(ctx, w.EventKey); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SourceFile(ctx, file.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := db.WriteCollectedWithRegistrations(ctx, nil, nil, []SourceFileRecord{file}); err != nil {
		t.Fatal(err)
	}
	if gen, err := db.Generation(ctx); err != nil || gen != 1 {
		t.Fatalf("fingerprint-only registration affected stats generation: %d %v", gen, err)
	}
}
