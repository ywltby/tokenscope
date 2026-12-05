package history_test

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/cache"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func portMigrationExec(t *testing.T, db *sql.DB, statement string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
}

func portMigrationClose(t *testing.T, d interface{ Close() error }) {
	t.Helper()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

func portMigrationSchema(t *testing.T, path string, schema string) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	portMigrationExec(t, db, schema)
	return db
}

const portMigrationInsert = `INSERT INTO usage_events(event_key, app, ts_seconds, ts_nanos, model_raw,
model_identity, identity_revision, session_id, record_id, project_key, session_initial_cwd, event_cwd,
input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, origin_rank, observed_at_utc,
observed_at_seconds, observed_at_nanos, parser_revision)
VALUES(?,?,?,?,?,?,1,?,?,NULL,NULL,NULL,?,?,'0','0',1,'1970-01-01T00:00:00Z',?,?,1)`

func portMigrationVersionCount(t *testing.T, path string) (int, int) {
	t.Helper()
	db, err := sqliteengine.OpenReadOnly(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer portMigrationClose(t, db)
	var version, count int
	if err := db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM usage_events`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return version, count
}

func TestPortHistoryMigrationConcurrentFirstOpenMakesOneRecoverableBackup(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "data", "history.db")
	portMigrationClose(t, portMigrationSchema(t, path, history.PortTestHistoryV1))
	start := make(chan struct{})
	errs := make(chan error, 8)
	var group sync.WaitGroup
	for range cap(errs) {
		group.Go(func() {
			<-start
			db, err := history.Open(t.Context(), path)
			if err == nil {
				err = db.Close()
			}
			errs <- err
		})
	}
	close(start)
	group.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent first open failed: %v", err)
		}
	}
	backup := path + ".backup-v1"
	if files, err := filepath.Glob(path + ".backup-v*"); err != nil || len(files) != 1 || files[0] != backup {
		t.Fatalf("expected a single v1 backup: %v %v", files, err)
	}
	if version, count := portMigrationVersionCount(t, backup); version != 1 || count != 0 {
		t.Fatalf("expected intact blank v1 backup, version=%d, rows=%d", version, count)
	}
	if version, _ := portMigrationVersionCount(t, path); version != history.SchemaVersion {
		t.Fatalf("expected one final migrated version, got %d", version)
	}
}

func TestPortHistoryMigrationBackfillsRFC3339WhileKeepingSubsecondsSeparate(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "history.db")
	old := portMigrationSchema(t, path, history.PortTestHistoryV1)
	for _, row := range []struct {
		key string
		sec int64
		ns  int
	}{{"k-frac", 1_784_307_601, 500_000_000}, {"k-sec", 1_784_307_600, 0}} {
		portMigrationExec(t, old, portMigrationInsert, row.key, "codex", row.sec, row.ns, "gpt-5.6", "gpt56", nil, nil, "1", "2", row.sec, row.ns)
	}
	portMigrationClose(t, old)
	h, err := history.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	portMigrationClose(t, h)
	db, err := sqliteengine.OpenReadOnly(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer portMigrationClose(t, db)
	for _, want := range []struct {
		key, stamp string
		sec        int64
		ns         int
	}{{"k-frac", "2026-07-17T17:00:01Z", 1_784_307_601, 500_000_000}, {"k-sec", "2026-07-17T17:00:00Z", 1_784_307_600, 0}} {
		var stamp string
		var sec int64
		var ns int
		if err := db.QueryRowContext(t.Context(), `SELECT observed_at_utc,observed_at_seconds,observed_at_nanos FROM usage_events WHERE event_key=?`, want.key).Scan(&stamp, &sec, &ns); err != nil || stamp != want.stamp || sec != want.sec || ns != want.ns {
			t.Fatalf("%s backfill %s/%d/%d, expected %+v: %v", want.key, stamp, sec, ns, want, err)
		}
	}
}

func TestPortHistoryMigrationV2PollutionRepairsOnUnforcedRescan(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data, src := filepath.Join(root, "data"), filepath.Join(root, "claude")
	path, log := filepath.Join(data, "history.db"), filepath.Join(src, "projects", "p", "s1.jsonl")
	const body = `{"type":"user","timestamp":"2026-09-15T08:00:00.000Z","sessionId":"s1c","cwd":"/work/app","message":{"role":"user"}}
{"type":"assistant","timestamp":"2026-09-15T08:00:05.000Z","sessionId":"s1c","message":{"id":"m1","model":"claude-opus-5-5","usage":{"input_tokens":10,"output_tokens":21,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}
`
	if err := os.MkdirAll(filepath.Dir(log), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	meta, err := os.Stat(log)
	if err != nil {
		t.Fatal(err)
	}
	canonical := func(p string) string {
		t.Helper()
		c, err := discovery.CanonicalPath(p)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ToLower(c)
	}
	old := portMigrationSchema(t, path, history.PortTestHistoryV2)
	for i, key := range []string{"native|codex|/logs/a.jsonl|0|fp1", "native|codex|/archive/a.jsonl|0|fp2"} {
		portMigrationExec(t, old, portMigrationInsert, key, "codex", 1784307600, 0, "gpt-x", "gptx", "s1", nil, "100", "20", 1792000000+100*i, 0)
		portMigrationExec(t, old, `INSERT INTO event_origins(event_id,origin_kind,origin_key,app,parser_revision,ts_precision_seconds)
VALUES((SELECT id FROM usage_events WHERE event_key=?),'native_file',?,'codex',1,0)`, key, key)
	}
	const claudeEvent = "native|claude-code|old/c.jsonl|1|fpc"
	portMigrationExec(t, old, portMigrationInsert, claudeEvent, "claude-code", 1784307700, 0,
		"claude-opus-5-5", "claudeopus55", "s1c", "m1", "10", "6", 1792000000, 0)
	portMigrationExec(t, old, `INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value,created_generation)
VALUES((SELECT id FROM usage_events WHERE event_key=?),'claude-code','claude-message','s1c|m1',0)`, claudeEvent)
	fp := fmt.Sprintf("%d:%d", meta.Size(), meta.ModTime().UnixMilli())
	portMigrationExec(t, old, `INSERT INTO source_files(app,root,path,fingerprint,size_bytes,mtime_ms,context_revision,state) VALUES('claude-code',?,?,?,?,?,'','present')`,
		canonical(src), canonical(log), fp, meta.Size(), meta.ModTime().UnixMilli())
	portMigrationClose(t, old)
	upgraded, err := history.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer portMigrationClose(t, upgraded)
	backup := path + ".backup-v2"
	if version, count := portMigrationVersionCount(t, backup); version != 2 || count != 3 {
		t.Fatalf("backup must retain all three original v2 rows: version=%d count=%d", version, count)
	}
	backupBytes, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	justMigrated, err := sqliteengine.OpenReadOnly(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var rows, origins, aliases, input, output int
	if err := justMigrated.QueryRowContext(t.Context(), `SELECT COUNT(*),(SELECT COUNT(*) FROM event_origins),(SELECT COUNT(*) FROM event_aliases),SUM(CAST(input_tokens AS INTEGER)),SUM(CAST(output_tokens AS INTEGER)) FROM usage_events`).Scan(&rows, &origins, &aliases, &input, &output); err != nil {
		_ = justMigrated.Close()
		t.Fatal(err)
	}
	portMigrationClose(t, justMigrated)
	if rows != 2 || origins != 2 || aliases != 2 || input != 110 || output != 26 {
		t.Fatalf("migration must merge Codex but cannot guess Claude terminal values: rows/origins/aliases/in/out=%d/%d/%d/%d/%d", rows, origins, aliases, input, output)
	}
	tz := "UTC"
	opts := report.SummaryOptions{DataDir: data, SourcePlans: []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}},
		By: aggregate.ByAgent, Trigger: report.Manual, Timezone: &tz, AsOf: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
	s := report.NewService(report.ServiceConfig{})
	t.Cleanup(func() { _ = s.Close() })
	for range 2 {
		view, err := s.Summary(t.Context(), opts)
		if err != nil || view.Totals.Requests != 2 || view.Totals.Tokens.Input.String() != "110" || view.Totals.Tokens.Output.String() != "41" {
			t.Fatalf("unchanged on-disk Claude log wasn't reparsed to obtain the actual terminal value: %+v %v", view.Totals, err)
		}
		s.Release(view.QueryID)
	}
	files, err := upgraded.SourceFiles(t.Context())
	if err != nil || len(files) != 1 || files[0].Fingerprint != fp || !strings.HasPrefix(files[0].ContextRevision, fmt.Sprintf("%d|", report.ParseRulesRevision)) {
		t.Fatalf("unchanged file didn't get new parser registration: %+v %v", files, err)
	}
	portMigrationClose(t, s)
	again, err := history.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	portMigrationClose(t, again)
	if matches, err := filepath.Glob(path + ".backup-v*"); err != nil || len(matches) != 1 || matches[0] != backup {
		t.Fatalf("current-version reopen must not generate a second backup: %v %v", matches, err)
	}
	if same, err := os.ReadFile(backup); err != nil || !bytes.Equal(backupBytes, same) {
		t.Fatalf("current-version reopen changed the v2 backup: %v", err)
	}
}

func TestPortHistoryMigrationRetryCorruptLegacySourceAndMergeClaudeReplay(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	legacy, prepared := filepath.Join(root, "cache.db"), filepath.Join(root, "ready.db")
	data, source := filepath.Join(root, "data"), filepath.Join(root, "claude")
	if err := os.WriteFile(legacy, []byte("this is not a sqlite database"), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := history.Open(t.Context(), filepath.Join(data, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer portMigrationClose(t, h)
	options := cache.LegacyOptions{MaxBytes: 1 << 20, ModelIdentity: modelid.IdentityKey}
	bad, err := cache.MigrateLegacy(t.Context(), h, legacy, options)
	if err == nil || bad != nil {
		t.Fatalf("corrupt legacy cache cannot be marked complete: %+v %v", bad, err)
	}
	if seen, err := h.LegacyMigrated(t.Context()); err != nil || seen {
		t.Fatalf("legacy marker set despite failure: %v %v", seen, err)
	}
	if gen, err := h.Generation(t.Context()); err != nil || gen != 0 {
		t.Fatalf("unreadable legacy cache unexpectedly advanced generation: %d %v", gen, err)
	}
	old := portMigrationSchema(t, prepared, `
CREATE TABLE files(id INTEGER PRIMARY KEY,path TEXT UNIQUE NOT NULL,agent TEXT NOT NULL,size INTEGER NOT NULL,mtime_ms INTEGER NOT NULL);
CREATE TABLE events(file_id INTEGER NOT NULL REFERENCES files(id),ts TEXT NOT NULL,record_id TEXT NOT NULL,model TEXT NOT NULL,session_id TEXT NOT NULL,project TEXT NOT NULL,input INTEGER NOT NULL,output INTEGER NOT NULL,cache_write INTEGER NOT NULL,cache_read INTEGER NOT NULL);
INSERT INTO files VALUES(1,'/synthetic/legacy-origin.jsonl','claude',100,0);
INSERT INTO events VALUES(1,'2026-07-17T08:00:00Z','m1','claude-sonnet-4-5','s1','/work/main',10,5,1,2);
`)
	portMigrationClose(t, old)
	// Both known absolute paths are direct children of the synthetic fixture.
	// Preserve the corrupt witness rather than deleting it for the retry.
	if err := os.Rename(legacy, filepath.Join(root, "cache-corrupt.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(prepared, legacy); err != nil {
		t.Fatal(err)
	}
	good, err := cache.MigrateLegacy(t.Context(), h, legacy, options)
	if err != nil || good == nil || good.Inserted != 1 || good.EventsSeen != 1 {
		t.Fatalf("valid replacement did not retry at the original path: %+v %v", good, err)
	}
	if seen, err := h.LegacyMigrated(t.Context()); err != nil || !seen {
		t.Fatalf("successful retry omitted legacy marker: %v %v", seen, err)
	}
	log := filepath.Join(source, "projects", "a", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(log), 0700); err != nil {
		t.Fatal(err)
	}
	const claude = `{"type":"assistant","timestamp":"2026-07-17T08:00:00Z","sessionId":"s1","cwd":"/work/main","message":{"id":"m1","model":"claude-sonnet-4-5","usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":1,"cache_read_input_tokens":2}}}`
	if err := os.WriteFile(log, []byte(claude), 0600); err != nil {
		t.Fatal(err)
	}
	tz := "UTC"
	s := report.NewService(report.ServiceConfig{})
	defer portMigrationClose(t, s)
	view, err := s.Summary(t.Context(), report.SummaryOptions{DataDir: data, SourcePlans: []report.SourcePlan{{Agent: model.ClaudeCode, Root: source}},
		AsOf: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), Timezone: &tz, By: aggregate.ByAgent, Trigger: report.Manual})
	if err != nil || view.Totals.Requests != 1 || view.Totals.Tokens.Input.String() != "10" || view.Totals.Tokens.Output.String() != "5" ||
		view.Totals.Tokens.CacheWrite.String() != "1" || view.Totals.Tokens.CacheRead.String() != "2" {
		t.Fatalf("native replay must enrich the migrated fact, not add it twice: %+v %v", view.Totals, err)
	}
	s.Release(view.QueryID)
	if count, err := h.EventCountOf(t.Context(), model.ClaudeCode); err != nil || count != 1 {
		t.Fatalf("migrated Claude physical fact count: %d %v", count, err)
	}
}
