package cache_test

import (
	"context"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/cache"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const legacyV10Expected = `{"schema_version":1,"events":[
{"app":"claude-code","session_id":"s-alpha","record_id":"m1","model_raw":"claude-sonnet-4-5","project_key":"C:/work/alpha","session_initial_cwd":"C:/work/alpha","event_cwd":null,"input_tokens":100,"output_tokens":20,"cache_write_tokens":0,"cache_read_tokens":0},
{"app":"claude-code","session_id":"s-alpha","record_id":"m2","model_raw":"claude-sonnet-4-5","project_key":"C:/work/alpha","session_initial_cwd":"C:/work/alpha","event_cwd":"C:/work/alpha/src","input_tokens":50,"output_tokens":10,"cache_write_tokens":0,"cache_read_tokens":0},
{"app":"claude-code","session_id":"s-beta","record_id":"m3","model_raw":"claude-sonnet-4-5","project_key":"C:/work/beta","session_initial_cwd":"C:/work/beta","event_cwd":null,"input_tokens":30,"output_tokens":5,"cache_write_tokens":0,"cache_read_tokens":0}
]}`

func runPython(t *testing.T, script string, args ...string) {
	t.Helper()
	command := exec.Command("python", append([]string{"-B", "-X", "utf8", filepath.Join("..", "..", "..", "scripts", script)}, args...)...)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	} else {
		t.Logf("%s", out)
	}
}

func TestLegacyV10MigrationMatchesManifestAndRunsOnce(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	source := filepath.Join(root, "source")
	input := filepath.Join(source, "cache.db")
	output := filepath.Join(root, "history.db")
	if _, err := os.Stat(input); !os.IsNotExist(err) {
		t.Fatalf("legacy generator output was not absent: %v", err)
	}
	runPython(t, "make_legacy_cache.py", input)
	before, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(input)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := history.Open(ctx, output)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	options := cache.LegacyOptions{MaxBytes: 8 << 20, ModelIdentity: func(raw string) string { return raw }}
	report, err := cache.MigrateLegacy(ctx, db, input, options)
	if err != nil || report == nil || report.Inserted != 3 || report.Files != 2 || report.EventsSeen != 3 || report.Rejected != 0 {
		t.Fatalf("unexpected legacy result %+v %v", report, err)
	}
	generation, err := db.Generation(ctx)
	if err != nil || generation != 1 {
		t.Fatalf("generation after migration %d, %v", generation, err)
	}
	if result, err := cache.MigrateLegacy(ctx, db, input, options); err != nil || result != nil {
		t.Fatalf("migration ran twice: %+v %v", result, err)
	}
	if next, err := db.Generation(ctx); err != nil || next != generation {
		t.Fatalf("replay advanced generation: %d %v", next, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, "expected.json")
	if err := os.WriteFile(manifest, []byte(legacyV10Expected), 0600); err != nil {
		t.Fatal(err)
	}
	runPython(t, "inspect_history.py", output, "--verify-manifest", manifest)
	after, err := os.ReadFile(input)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("legacy source bytes changed: %v", err)
	}
	stat, err := os.Stat(input)
	dir, listErr := os.ReadDir(source)
	if err != nil || listErr != nil || !stat.ModTime().Equal(info.ModTime()) || len(dir) != 1 || dir[0].Name() != "cache.db" {
		t.Fatalf("legacy source directory or mtime changed: %v %v %v", dir, err, listErr)
	}
}

func TestHotLegacyRollbackJournalRejectsWithoutCompleting(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	input := filepath.Join(root, "src", "cache.db")
	runPython(t, "make_legacy_cache.py", input)
	journal := []byte("simulated nonempty SQLite rollback journal")
	if err := os.WriteFile(input+"-journal", journal, 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := history.Open(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	options := cache.LegacyOptions{MaxBytes: 1 << 20, ModelIdentity: func(raw string) string { return raw }}
	if result, err := cache.MigrateLegacy(ctx, db, input, options); err == nil || result != nil {
		t.Fatalf("hot journal accepted: %+v %v", result, err)
	}
	if done, err := db.LegacyMigrated(ctx); err != nil || done {
		t.Fatalf("dirty source marked complete: %v %v", done, err)
	}
	if got, err := os.ReadFile(input + "-journal"); err != nil || string(got) != string(journal) {
		t.Fatalf("source journal changed: %v", err)
	}
}

func TestV3CachePreservesAliasAndPositionAfterRejectedRows(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	input := filepath.Join(root, "cache.db")
	old, err := sqliteengine.OpenReadWrite(input, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { old.Close() })
	if _, err := old.Exec(`
CREATE TABLE files (
  id INTEGER PRIMARY KEY, path TEXT UNIQUE NOT NULL, agent TEXT NOT NULL, size INTEGER NOT NULL, mtime_ms INTEGER NOT NULL);
CREATE TABLE events (
  file_id INTEGER NOT NULL REFERENCES files(id), ts TEXT NOT NULL, record_id TEXT NOT NULL,
  model TEXT NOT NULL, session_id TEXT NOT NULL, project TEXT NOT NULL,
  input INTEGER NOT NULL, output INTEGER NOT NULL, cache_write INTEGER NOT NULL, cache_read INTEGER NOT NULL);
INSERT INTO files VALUES (1,'/synthetic/c.jsonl','claude',100,0),(2,'/synthetic/o.jsonl','codex',100,0);
INSERT INTO events VALUES
  (1,'2026-07-17T08:00:00Z','negative','raw-claude','cs','synthetic',-1,1,0,0),
  (1,'not a timestamp','bad-clock','raw-claude','cs','synthetic',4,1,0,0),
  (1,'2026-07-17T08:00:00Z','overflow','raw-claude','cs','synthetic',9223372036854775807,9223372036854775807,1,1),
  (1,'2026-07-17T08:00:00Z','good','raw-claude','cs','synthetic',4,1,0,0),
  (2,'2026-07-17T08:00:00Z','','raw-codex','os','synthetic',1,2,3,4),
  (2,'2026-07-17T08:00:00Z','response','raw-codex','os','synthetic',1,2,3,4);
`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	path := filepath.Join(root, "history.db")
	db, err := history.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	opts := cache.LegacyOptions{MaxBytes: 8 << 20}
	if result, err := cache.MigrateLegacy(ctx, db, input, opts); err == nil || result != nil {
		t.Fatalf("migration silently selected a default model identity: %+v %v", result, err)
	}
	if done, err := db.LegacyMigrated(ctx); done || err != nil {
		t.Fatalf("failed read was marked complete: %v %v", done, err)
	}
	opts.ModelIdentity = func(raw string) string { return "test-" + raw }
	report, err := cache.MigrateLegacy(ctx, db, input, opts)
	if err != nil || report == nil || report.Files != 2 || report.EventsSeen != 5 ||
		report.Rejected != 3 || report.Inserted != 3 {
		t.Fatalf("legacy report = %+v, %v; want 5 seen/3 rejected/3 inserted across 2 files", report, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	read, err := sqliteengine.OpenReadOnly(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { read.Close() })
	rows, err := read.Query(`SELECT e.event_key,e.model_identity,a.identity_scheme,a.identity_value,
o.origin_kind,o.origin_key,o.parser_revision
FROM usage_events e JOIN event_aliases a ON e.id=a.event_id
JOIN event_origins o ON o.event_id=e.id ORDER BY e.event_key`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type witness struct {
		key, identity, scheme, alias, kind, origin string
		parserRevision                             int
	}
	var got []witness
	for rows.Next() {
		var w witness
		if err := rows.Scan(&w.key, &w.identity, &w.scheme, &w.alias, &w.kind, &w.origin, &w.parserRevision); err != nil {
			t.Fatal(err)
		}
		got = append(got, w)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []witness{
		{"legacy-cache|claude-code|/synthetic/c.jsonl|2", "test-raw-claude", "claude-message", "cs|good",
			"legacy_cache", "legacy-cache|claude-code|/synthetic/c.jsonl|2", 0},
		{"legacy-cache|codex|/synthetic/o.jsonl|0", "test-raw-codex", "codex-usage", "os|raw-codex|1|2|3|4",
			"legacy_cache", "legacy-cache|codex|/synthetic/o.jsonl|0", 0},
		{"legacy-cache|codex|/synthetic/o.jsonl|1", "test-raw-codex", "codex-response", "codex|1|os|response",
			"legacy_cache", "legacy-cache|codex|/synthetic/o.jsonl|1", 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy identity or original line positions changed\n got %+v\nwant %+v", got, want)
	}
}

func TestMissingLegacyCacheMarksOnceWithoutCreatingSource(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ctx := context.Background()
	db, err := history.Open(ctx, filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dir := filepath.Join(root, "not-created")
	input := filepath.Join(dir, "cache.db")
	report, err := cache.MigrateLegacy(ctx, db, input, cache.LegacyOptions{MaxBytes: 8 << 20})
	if err != nil || report == nil || *report != (cache.LegacyMigrationReport{}) {
		t.Fatalf("missing legacy source = %+v, %v", report, err)
	}
	if result, err := cache.MigrateLegacy(ctx, db, input, cache.LegacyOptions{}); err != nil || result != nil {
		t.Fatalf("no-data marker did not guard repeat call: %+v, %v", result, err)
	}
	generation, genErr := db.Generation(ctx)
	if _, err := os.Stat(dir); !os.IsNotExist(err) || genErr != nil || generation != 0 {
		t.Fatalf("empty migration created a source or changed generation: %d, %v, %v", generation, genErr, err)
	}
}

func TestLegacyV10MigratesWALOnlyEventWithoutCreatingSHM(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	seed := filepath.Join(root, "writer", "cache.db")
	if _, err := os.Lstat(seed); !os.IsNotExist(err) {
		t.Fatalf("legacy generator path was not fresh: %v", err)
	}
	runPython(t, "make_legacy_cache.py", seed)
	mainBytes, walBytes := seedCacheWALOnly(t, seed)
	raw, err := sqliteengine.OpenSnapshotReadOnly(mainBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	count, err := raw.QueryString("SELECT count(*) FROM events")
	if err != nil || count != "3" {
		t.Fatalf("main-only control has %s rows (%v); expected exactly 3", count, err)
	}
	walCount, err := raw.QueryString("SELECT count(*) FROM events WHERE record_id='wal-only'")
	if err != nil || walCount != "0" {
		t.Fatalf("the extra row must not exist in the main file: %s, %v", walCount, err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	source := filepath.Join(root, "source")
	input := filepath.Join(source, "cache.db")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	// Copy only the frozen main and WAL files into the source under test.
	// No SQLite connection has ever opened the source directory on disk.
	if err := os.WriteFile(input, mainBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input+"-wal", walBytes, 0600); err != nil {
		t.Fatal(err)
	}
	before := legacySourceFingerprint(t, source)
	if len(before) != 3 || before[1].name != "cache.db" || before[2].name != "cache.db-wal" {
		t.Fatalf("unexpected initial source entries; must not contain SHM: %+v", before)
	}

	ctx := context.Background()
	path := filepath.Join(root, "history.db")
	db, err := history.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	options := cache.LegacyOptions{
		MaxBytes:      int64(len(mainBytes) + len(walBytes)),
		ModelIdentity: func(raw string) string { return raw },
	}
	report, err := cache.MigrateLegacy(ctx, db, input, options)
	if err != nil || report == nil || report.Files != 2 || report.EventsSeen != 4 ||
		report.Inserted != 4 || report.Rejected != 0 {
		t.Fatalf("WAL migration = %+v, %v; expected 4 events", report, err)
	}
	if generation, err := db.Generation(ctx); err != nil || generation != 1 {
		t.Fatalf("migration generation = %d, %v; expected one atomic commit", generation, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	converted, err := sqliteengine.OpenReadOnly(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer converted.Close()
	var rows, prompt, response, projects int
	if err := converted.QueryRow(`SELECT COUNT(*),SUM(CAST(input_tokens AS INTEGER)),
SUM(CAST(output_tokens AS INTEGER)),COUNT(DISTINCT project_key) FROM usage_events`).Scan(&rows, &prompt, &response, &projects); err != nil {
		t.Fatal(err)
	}
	if rows != 4 || prompt != 1180 || response != 35 || projects != 2 {
		t.Fatalf("migration totals: rows=%d, input=%d, output=%d, projects=%d", rows, prompt, response, projects)
	}

	type eventWitness struct {
		key, app, stamp, model, modelKey, session, record, project, initial string
		input, output, cacheWrite, cacheRead, scheme, alias, originKind     string
		origin, originRevision                                              string
		eventCWD                                                            *string
	}
	var got eventWitness
	if err := converted.QueryRow(`SELECT e.event_key,e.app,e.observed_at_utc,e.model_raw,e.model_identity,
e.session_id,e.record_id,e.project_key,e.session_initial_cwd,
e.input_tokens,e.output_tokens,e.cache_write_tokens,e.cache_read_tokens,
a.identity_scheme,a.identity_value,o.origin_kind,o.origin_key,
CAST(o.parser_revision AS TEXT),e.event_cwd
FROM usage_events e JOIN event_aliases a ON e.id=a.event_id
JOIN event_origins o ON e.id=o.event_id WHERE e.record_id='wal-only'`).Scan(
		&got.key, &got.app, &got.stamp, &got.model, &got.modelKey, &got.session, &got.record, &got.project, &got.initial,
		&got.input, &got.output, &got.cacheWrite, &got.cacheRead, &got.scheme, &got.alias, &got.originKind,
		&got.origin, &got.originRevision, &got.eventCWD); err != nil {
		t.Fatal(err)
	}
	key := "legacy-cache|claude-code|/logs/legacy/alpha/sess.jsonl|2"
	want := eventWitness{
		key: key, app: "claude-code", stamp: "2026-07-17T08:00:00Z",
		model: "claude-sonnet-4-5", modelKey: "claude-sonnet-4-5", session: "s-alpha", record: "wal-only",
		project: "C:/work/alpha", initial: "C:/work/alpha", input: "1000", output: "0", cacheWrite: "0", cacheRead: "0",
		scheme: "claude-message", alias: "s-alpha|wal-only", originKind: "legacy_cache", origin: key, originRevision: "0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("extra WAL row was not migrated exactly\n got %+v\nwant %+v", got, want)
	}

	after := legacySourceFingerprint(t, source)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("source contents or directory metadata changed (including any new SHM)\nbefore=%+v\n after=%+v", before, after)
	}
	t.Log("main-only positive read = 3, WAL migration = 4 with exact WAL-only row; source hashes, sizes, times and entries unchanged, no SHM")
}

func seedCacheWALOnly(t *testing.T, path string) ([]byte, []byte) {
	t.Helper()
	writer, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	for _, query := range []string{
		"PRAGMA wal_autocheckpoint=0",
		"PRAGMA wal_checkpoint(TRUNCATE)",
		`INSERT INTO events(file_id,ts,record_id,model,session_id,project,session_initial_cwd,event_cwd,
input,output,cache_write,cache_read)
SELECT file_id,ts,'wal-only',model,session_id,project,session_initial_cwd,event_cwd,1000,0,0,0
FROM events WHERE record_id='m1'`,
	} {
		if _, err := writer.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	main, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wal, err := os.ReadFile(path + "-wal")
	if err != nil || len(wal) <= 32 {
		t.Fatalf("no committed WAL frame captured: len=%d, err=%v", len(wal), err)
	}
	// The last writer can checkpoint on close. Return the copied bytes
	// captured before it closes, never the writer's live file paths.
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return main, wal
}

type legacyFingerprint struct {
	name string
	size uint64
	mod  time.Time
	hash [sha256.Size]byte
}

func legacySourceFingerprint(t *testing.T, dir string) []legacyFingerprint {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := fsutil.InspectNoFollow(dir)
	if err != nil || !parent.IsDir || parent.Reparse {
		t.Fatalf("source metadata: %+v, %v", parent, err)
	}
	out := []legacyFingerprint{{name: ".", size: parent.Size, mod: parent.Modified}}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		meta, err := fsutil.InspectNoFollow(path)
		if err != nil || meta.IsDir || meta.Reparse {
			t.Fatalf("source member metadata %q: %+v, %v", path, meta, err)
		}
		body, err := os.ReadFile(path)
		if err != nil || uint64(len(body)) != meta.Size {
			t.Fatalf("fingerprint source member %q: size=%d read=%d, %v", path, meta.Size, len(body), err)
		}
		out = append(out, legacyFingerprint{entry.Name(), meta.Size, meta.Modified, sha256.Sum256(body)})
	}
	return out
}
