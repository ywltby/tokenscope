package history

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

//go:embed sql/schema.sql
var sqlcSchema string

func TestFreshMigrationMatchesSQLcV9AndReopenDoesNotBackup(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ctx := context.Background()
	path := filepath.Join(root, "history.db")
	db := openMigrationFixture(t, path)
	if err := migrate(ctx, db, path); err != nil {
		t.Fatal(err)
	}
	assertFixtureVersion(t, db, SchemaVersion)
	assertMeta(t, db, "generation", "0")
	assertMeta(t, db, "parser_revision", "3")
	assertMeta(t, db, "identity_revision", "1")
	assertMeta(t, db, "max_event_id", "0")
	var created string
	if err := db.QueryRow("SELECT value FROM history_meta WHERE key='created_utc'").Scan(&created); err != nil {
		t.Fatal(err)
	}
	if _, err := time.Parse(time.RFC3339Nano, created); err != nil {
		t.Fatalf("bad UTC creation metadata %q: %v", created, err)
	}

	tables := []string{"ccs_daily_usage", "event_aliases", "event_file_observations", "event_origins",
		"history_meta", "import_runs", "source_files", "usage_events", "mimo_observations", "mimo_session_directories", "mimo_import_signatures", "mimo_workspaces", "mimo_source_signatures",
		"antigravity_ide_groups", "antigravity_ide_group_responses", "opencode_session_totals"}
	ddl := schemaObjects(t, db)
	for _, table := range tables {
		if _, ok := ddl[table]; !ok {
			t.Errorf("missing table %s", table)
		}
	}
	if len(ddl) != 26 {
		t.Errorf("expected 16 tables and 10 explicit indexes, got %v", ddl)
	}
	schemaFixture := openMigrationFixture(t, filepath.Join(root, "sqlc.db"))
	execFixture(t, schemaFixture, sqlcSchema)
	declared := schemaObjects(t, schemaFixture)
	for name, sql := range ddl {
		if declared[name] != sql {
			t.Errorf("schema object %s differs from sqlc DDL\n runtime: %s\n declared: %s", name, sql, declared[name])
		}
	}
	if len(declared) != len(ddl) {
		t.Errorf("schema object count: sqlc=%d migrated=%d", len(declared), len(ddl))
	}

	closeFixture(t, db)
	db = openMigrationFixture(t, path)
	if err := migrate(ctx, db, path); err != nil {
		t.Fatal(err)
	}
	assertMeta(t, db, "created_utc", created)
	backups, err := filepath.Glob(path + ".backup-v*")
	if err != nil || len(backups) != 0 {
		t.Fatalf("fresh/latest opens must not produce an upgrade backup: %v (%v)", backups, err)
	}
}

func TestMigrateV1V2V5V6V7V8PreservingFactsAndRecoverableBackup(t *testing.T) {
	for _, tc := range []struct {
		version int
		high    string
	}{{1, "1"}, {2, "42"}, {5, "73"}, {6, "73"}, {7, "73"}, {8, "73"}, {10, "73"}, {11, "73"}, {12, "73"}, {14, "73"}} {
		t.Run(fmt.Sprintf("v%d", tc.version), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			path := filepath.Join(root, "有单引号's-history", "history.db")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			db := openMigrationFixture(t, path)
			if tc.version >= 6 {
				seedLegacy(t, db, 5)
				execFixture(t, db, schemaV6+"; PRAGMA user_version=6")
				if tc.version >= 7 {
					execFixture(t, db, schemaV7+`
                    ALTER TABLE usage_events ADD COLUMN model_missing INTEGER NOT NULL DEFAULT 0;
                    ALTER TABLE usage_events ADD COLUMN cwd_evidence TEXT NOT NULL DEFAULT '';
                    ALTER TABLE usage_events ADD COLUMN source_updated_ms INTEGER NOT NULL DEFAULT 0;
                    INSERT INTO mimo_observations VALUES ('req','owner','sig','import','','','',0,'',0,0);
                    PRAGMA user_version=7;`)
					if tc.version >= 8 {
						execFixture(t, db, schemaV8+"; PRAGMA user_version=8")
						if tc.version >= 10 {
							execFixture(t, db, schemaV9+schemaV10+"; PRAGMA user_version=10")
						}
						if tc.version >= 11 {
							execFixture(t, db, "ALTER TABLE usage_events ADD COLUMN observed_requests INTEGER NOT NULL DEFAULT 0 CHECK (observed_requests >= 0); PRAGMA user_version=11")
						}
						if tc.version >= 12 {
							execFixture(t, db, "ALTER TABLE usage_events ADD COLUMN request_usage TEXT NOT NULL DEFAULT ''; PRAGMA user_version=12")
						}
						if tc.version == 14 {
							execFixture(t, db, `ALTER TABLE usage_events ADD COLUMN codex_speed_tier TEXT NOT NULL DEFAULT '';
        ALTER TABLE usage_events ADD COLUMN codex_reasoning_effort TEXT NOT NULL DEFAULT '';`+schemaV14+"PRAGMA user_version=14")
						}
					}
				}
			} else {
				seedLegacy(t, db, tc.version)
			}
			if err := migrate(context.Background(), db, path); err != nil {
				t.Fatal(err)
			}
			assertFixtureVersion(t, db, SchemaVersion)
			assertMeta(t, db, "generation", "41")
			assertMeta(t, db, "parser_revision", "2")
			assertMeta(t, db, "max_event_id", tc.high)
			if tc.version >= 7 {
				var sig string
				if err := db.QueryRow("SELECT signature FROM mimo_import_signatures WHERE request_key='req'").Scan(&sig); err != nil || sig != "sig" {
					t.Fatal(sig, err)
				}
			}
			var marked int
			if err := db.QueryRow("SELECT count(*) FROM usage_events WHERE model_missing<>0 OR cwd_evidence<>'' OR source_updated_ms<>0 OR observed_requests<>0 OR request_usage<>'' OR speed_tier<>'' OR reasoning_effort<>''").Scan(&marked); err != nil || marked != 0 {
				t.Fatalf("unexpected source metadata on pre-existing rows: %d / %v", marked, err)
			}

			var count int
			var survivor int64
			var observedUTC string
			var observedNanos int
			var split5m, split1h sql.NullString
			if err := db.QueryRow("SELECT COUNT(*), MIN(id), MIN(observed_at_utc), MIN(observed_at_nanos), MIN(cache_write_5m), MIN(cache_write_1h) FROM usage_events").Scan(&count, &survivor, &observedUTC, &observedNanos, &split5m, &split1h); err != nil {
				t.Fatal(err)
			}
			if count != 1 || survivor != 1 || observedNanos != 123000000 {
				t.Fatalf("migration changed origin/identity/time: count=%d survivor=%d nanos=%d", count, survivor, observedNanos)
			}
			if tc.version <= 2 {
				if observedUTC != "2026-07-17T17:00:01Z" || split5m.Valid || split1h.Valid {
					t.Fatalf("v3/v5 migration changed timestamp/split semantics: %q, %+v, %+v", observedUTC, split5m, split1h)
				}
				var id int64
				if err := db.QueryRow("SELECT event_id FROM event_aliases WHERE identity_scheme='codex-usage'").Scan(&id); err != nil || id != 1 {
					t.Fatalf("wrong Codex replay alias: %d, %v", id, err)
				}
			} else if !split5m.Valid || split5m.String != "1" || !split1h.Valid || split1h.String != "2" {
				t.Fatalf("v5 cache buckets were lost: %+v %+v", split5m, split1h)
			}
			if tc.version == 2 {
				var owner, origin int64
				if err := db.QueryRow("SELECT event_id FROM event_aliases WHERE identity_value='loser-alias'").Scan(&owner); err != nil || owner != 1 {
					t.Fatalf("loser alias not transferred: %d, %v", owner, err)
				}
				if err := db.QueryRow("SELECT event_id FROM event_origins WHERE origin_key='loser-origin'").Scan(&origin); err != nil || origin != 1 {
					t.Fatalf("loser origin not transferred: %d, %v", origin, err)
				}
				var tz, amount string
				if err := db.QueryRow("SELECT COUNT(*), MIN(source_tz), MIN(source_cost_usd) FROM ccs_daily_usage").Scan(&count, &tz, &amount); err != nil ||
					count != 1 || tz != "Asia/Tokyo" || amount != "12144.004567890123456789" {
					t.Fatalf("v3 rollup did not keep exact oldest logical row: %d %s %s (%v)", count, tz, amount, err)
				}
			}

			backup := path + fmt.Sprintf(".backup-v%d", tc.version)
			wantRows := 1
			if tc.version == 2 {
				wantRows = 2
			}
			checkBackup(t, backup, tc.version, wantRows)
			saved, err := os.ReadFile(backup)
			if err != nil {
				t.Fatal(err)
			}
			closeFixture(t, db)
			db = openMigrationFixture(t, path)
			if err := migrate(context.Background(), db, path); err != nil {
				t.Fatal(err)
			}
			backups, err := filepath.Glob(path + ".backup-v*")
			if err != nil || len(backups) != 1 || backups[0] != backup {
				t.Fatalf("unexpected backups after repeated opening: %v (%v)", backups, err)
			}
			unchanged, err := os.ReadFile(backup)
			if err != nil || !bytes.Equal(saved, unchanged) {
				t.Fatalf("reopen overwrote the recovery file: %v", err)
			}
		})
	}
}

func TestMigrationKeepsAmbiguousCodexPairsSeparate(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "history.db")
	db := openMigrationFixture(t, path)
	defer closeFixture(t, db)
	seedLegacy(t, db, 2)
	// One duplicate pair is backfilled in v4, the other only once in v3.
	execFixture(t, db, `
UPDATE usage_events SET session_id='会话|b', model_raw='c';
INSERT INTO usage_events (id,event_key,app,ts_seconds,ts_nanos,model_raw,model_identity,identity_revision,
    session_id,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,origin_rank,
    observed_at_utc,observed_at_seconds,observed_at_nanos,parser_revision)
SELECT 2,'other',app,ts_seconds,ts_nanos,'b|c','bc',identity_revision,
    '会话',input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,origin_rank,
    observed_at_utc,observed_at_seconds,observed_at_nanos,parser_revision FROM usage_events WHERE id=1;`)
	if err := migrate(t.Context(), db, path); err != nil {
		t.Fatal(err)
	}
	counts := model.TokenCounts{Input: 6, Output: 4, CacheWrite: 3, CacheRead: 2}
	for id, value := range map[int]string{1: model.CodexUsageAlias("会话|b", "c", counts), 2: model.CodexUsageAlias("会话", "b|c", counts)} {
		var got int
		if err := db.QueryRowContext(t.Context(), `SELECT event_id FROM event_aliases WHERE identity_scheme='codex-usage' AND identity_value=?`, value).Scan(&got); err != nil || got != id {
			t.Fatalf("alias %q: got %d, want %d: %v", value, got, id, err)
		}
	}
	var owner int
	if err := db.QueryRowContext(t.Context(), `SELECT event_id FROM event_origins WHERE origin_key='loser-origin'`).Scan(&owner); err != nil || owner != 1 {
		t.Fatalf("wrong origin after migration: %d / %v", owner, err)
	}
}

func TestMigrationReusesGoodBackupAndRefusesCorruptOne(t *testing.T) {
	for _, good := range []bool{true, false} {
		t.Run(fmt.Sprintf("good=%v", good), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			path := filepath.Join(root, "history.db")
			db := openMigrationFixture(t, path)
			seedLegacy(t, db, 1)
			backup := path + ".backup-v1"
			ctx := context.Background()
			if good {
				if err := sqliteengine.VacuumInto(ctx, db, backup); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(backup, []byte("not a recoverable SQLite backup"), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(backup)
			if err != nil {
				t.Fatal(err)
			}
			err = migrate(ctx, db, path)
			if good {
				if err != nil {
					t.Fatal(err)
				}
				assertFixtureVersion(t, db, SchemaVersion)
			} else {
				if err == nil {
					t.Fatal("migration proceeded with corrupt recovery file")
				}
				assertFixtureVersion(t, db, 1)
			}
			after, err := os.ReadFile(backup)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("existing recovery file changed: %v", err)
			}
		})
	}
}

func TestFailedMigrationRollsBackAllStepsButKeepsOldBackup(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "history.db")
	db := openMigrationFixture(t, path)
	seedLegacy(t, db, 1)
	execFixture(t, db, "UPDATE usage_events SET ts_seconds=9223372036854775807")
	if err := migrate(context.Background(), db, path); err == nil {
		t.Fatal("v3 UTC backfill should fail its NOT NULL constraint for an out-of-range SQLite timestamp")
	}
	assertFixtureVersion(t, db, 1)
	assertMeta(t, db, "generation", "41")
	if objs := schemaObjects(t, db); len(objs) != 7 {
		t.Fatalf("failed migration did not roll back v2 and v3 changes: %v", objs)
	}
	checkBackup(t, path+".backup-v1", 1, 1)
}

func TestV9MetaRepairOnlyFillsMissingMetadata(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "history.db")
	db := openMigrationFixture(t, path)
	ctx := context.Background()
	if err := migrate(ctx, db, path); err != nil {
		t.Fatal(err)
	}
	execFixture(t, db, "UPDATE history_meta SET value='27' WHERE key='generation'; DELETE FROM history_meta WHERE key='max_event_id';")
	if err := migrate(ctx, db, path); err != nil {
		t.Fatal(err)
	}
	assertFixtureVersion(t, db, SchemaVersion)
	assertMeta(t, db, "generation", "27")
	assertMeta(t, db, "max_event_id", "0")
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM history_meta").Scan(&count); err != nil || count != 5 {
		t.Fatalf("unexpected metadata: %d, %v", count, err)
	}
}

func openMigrationFixture(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sqliteengine.OpenReadWrite(path, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFixture(t, db) })
	return db
}

func closeFixture(t *testing.T, db *sql.DB) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Errorf("close fixture: %v", err)
	}
}

func execFixture(t *testing.T, db *sql.DB, statements string) {
	t.Helper()
	if _, err := db.Exec(statements); err != nil {
		t.Fatalf("execute fixture SQL: %v", err)
	}
}

func assertFixtureVersion(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != want {
		t.Fatalf("SQLite user_version=%d (%v), want %d", version, err, want)
	}
}

func assertMeta(t *testing.T, db *sql.DB, key, want string) {
	t.Helper()
	var value string
	if err := db.QueryRow("SELECT value FROM history_meta WHERE key=?", key).Scan(&value); err != nil || value != want {
		t.Fatalf("history meta %s=%q (%v), want %q", key, value, err, want)
	}
}

func checkBackup(t *testing.T, backup string, version, wantEvents int) {
	t.Helper()
	prev, err := sqliteengine.OpenReadOnly(backup, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFixture(t, prev)
	assertFixtureVersion(t, prev, version)
	assertMeta(t, prev, "generation", "41")
	var events int
	if err := prev.QueryRow("SELECT COUNT(*) FROM usage_events").Scan(&events); err != nil || events != wantEvents {
		t.Fatalf("old backup contains %d events, %v; wanted %d", events, err, wantEvents)
	}
}

func schemaObjects(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query("SELECT name, sql FROM sqlite_schema WHERE type IN ('table','index') AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var name, sql string
		if err := rows.Scan(&name, &sql); err != nil {
			t.Fatal(err)
		}
		out[name] = strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || r == '"' {
				return -1
			}
			return r
		}, sql)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func seedLegacy(t *testing.T, db *sql.DB, version int) {
	t.Helper()
	if !slices.Contains([]int{1, 2, 5}, version) {
		t.Fatalf("unsupported synthetic seed v%d", version)
	}
	execFixture(t, db, rustV1Fixture)
	if version == 2 {
		execFixture(t, db, rustV2Fixture)
	}
	if version == 5 {
		execFixture(t, db, strings.Replace(rustV2Fixture, "UNIQUE(logical_source, day, source_tz, app, provider_id, model, request_model, pricing_model)",
			"UNIQUE(logical_source, day, app, provider_id, model, request_model, pricing_model)", 1))
		execFixture(t, db, "ALTER TABLE usage_events ADD COLUMN cache_write_5m TEXT; ALTER TABLE usage_events ADD COLUMN cache_write_1h TEXT;")
	}
	execFixture(t, db, `
INSERT INTO history_meta VALUES ('generation','41'),('parser_revision','2');
INSERT INTO usage_events (id, event_key, app, ts_seconds, ts_nanos, model_raw, model_identity, identity_revision,
  session_id, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, origin_rank, observed_at_utc,
  observed_at_seconds, observed_at_nanos, parser_revision)
VALUES (1,'winner','codex',1784307601,123000000,'gpt-5','gpt5',1,'session','6','4','3','2',2,
  '2025-01-01T00:00:00Z',1784307601,123000000,3);`)
	if version == 2 {
		execFixture(t, db, `
INSERT INTO usage_events (id,event_key,app,ts_seconds,ts_nanos,model_raw,model_identity,identity_revision,
    session_id,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,origin_rank,
    observed_at_utc,observed_at_seconds,observed_at_nanos,parser_revision)
SELECT 42,'loser',app,ts_seconds+1,ts_nanos,model_raw,model_identity,identity_revision,
    session_id,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,1,
    observed_at_utc,observed_at_seconds,observed_at_nanos,parser_revision FROM usage_events WHERE id=1;
INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value) VALUES (42,'codex','synthetic','loser-alias');
INSERT INTO event_origins(event_id,origin_kind,origin_key,app,parser_revision) VALUES (42,'native_file','loser-origin','codex',3);
INSERT INTO ccs_daily_usage (logical_source,day,source_tz,app,request_count,input_tokens,output_tokens,
    cache_write_tokens,cache_read_tokens,input_semantics,source_cost_usd)
VALUES ('fixture','2026-07-17','Asia/Tokyo','codex',1,'2','3','0','0',1,'12144.004567890123456789'),
       ('fixture','2026-07-17','Asia/Shanghai','codex',7,'3','8','0','0',1,'9');`)
	}
	if version == 5 {
		execFixture(t, db, "UPDATE usage_events SET cache_write_5m='1',cache_write_1h='2'; INSERT INTO history_meta VALUES ('max_event_id','73');")
	}
	execFixture(t, db, fmt.Sprintf("PRAGMA user_version=%d", version))
}

// These seed fixtures are frozen reference DDL from v0.11.0 (566b266), not
// aliases of the Go production migration strings.
const rustV1Fixture = `
CREATE TABLE IF NOT EXISTS history_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS source_files (
    id INTEGER PRIMARY KEY,
    app TEXT NOT NULL,
    root TEXT NOT NULL,
    path TEXT NOT NULL,
    fingerprint TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL DEFAULT 0,
    mtime_ms INTEGER NOT NULL DEFAULT 0,
    context_revision TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'present',
    last_seen_utc TEXT,
    last_success_utc TEXT,
    observations INTEGER NOT NULL DEFAULT 0,
    diagnostic TEXT,
    lines_seen INTEGER NOT NULL DEFAULT 0,
    bad_lines INTEGER NOT NULL DEFAULT 0,
    skipped_sidechain INTEGER NOT NULL DEFAULT 0,
    skipped_synthetic INTEGER NOT NULL DEFAULT 0,
    skipped_zero_usage INTEGER NOT NULL DEFAULT 0,
    skipped_no_model INTEGER NOT NULL DEFAULT 0,
    ignored_token_usage_record INTEGER NOT NULL DEFAULT 0,
    parsed_events INTEGER NOT NULL DEFAULT 0,
    UNIQUE(app, root, path)
);
CREATE TABLE IF NOT EXISTS usage_events (
    id INTEGER PRIMARY KEY,
    event_key TEXT NOT NULL UNIQUE,
    app TEXT NOT NULL,
    ts_seconds INTEGER NOT NULL,
    ts_nanos INTEGER NOT NULL CHECK (ts_nanos BETWEEN 0 AND 999999999),
    model_raw TEXT NOT NULL,
    model_identity TEXT NOT NULL,
    identity_revision INTEGER NOT NULL,
    session_id TEXT,
    record_id TEXT,
    project_key TEXT,
    session_initial_cwd TEXT,
    event_cwd TEXT,
    input_tokens TEXT NOT NULL,
    output_tokens TEXT NOT NULL,
    cache_write_tokens TEXT NOT NULL,
    cache_read_tokens TEXT NOT NULL,
    origin_rank INTEGER NOT NULL DEFAULT 1,
    observed_at_utc TEXT NOT NULL,
    observed_at_seconds INTEGER NOT NULL,
    observed_at_nanos INTEGER NOT NULL CHECK (observed_at_nanos BETWEEN 0 AND 999999999),
    parser_revision INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_time
    ON usage_events(ts_seconds, ts_nanos, id);
CREATE INDEX IF NOT EXISTS idx_usage_app_time
    ON usage_events(app, ts_seconds, ts_nanos, id);
CREATE INDEX IF NOT EXISTS idx_usage_project_time
    ON usage_events(project_key, ts_seconds, ts_nanos, id);
CREATE INDEX IF NOT EXISTS idx_usage_model_time
    ON usage_events(model_identity, ts_seconds, ts_nanos, id);
`

const rustV2Fixture = `
CREATE TABLE IF NOT EXISTS event_aliases (
    id INTEGER PRIMARY KEY,
    event_id INTEGER NOT NULL REFERENCES usage_events(id),
    app TEXT NOT NULL,
    identity_scheme TEXT NOT NULL,
    identity_value TEXT NOT NULL,
    created_generation INTEGER NOT NULL DEFAULT 0,
    UNIQUE(app, identity_scheme, identity_value)
);
CREATE INDEX IF NOT EXISTS idx_alias_event ON event_aliases(event_id);
CREATE TABLE IF NOT EXISTS event_origins (
    id INTEGER PRIMARY KEY,
    event_id INTEGER NOT NULL REFERENCES usage_events(id),
    origin_kind TEXT NOT NULL,
    origin_key TEXT NOT NULL,
    app TEXT NOT NULL,
    import_run_id INTEGER,
    parser_revision INTEGER NOT NULL,
    source_model_raw TEXT,
    pricing_model TEXT,
    source_cost_usd TEXT,
    ts_precision_seconds INTEGER NOT NULL DEFAULT 0,
    UNIQUE(origin_kind, origin_key)
);
CREATE INDEX IF NOT EXISTS idx_origin_event ON event_origins(event_id);
CREATE TABLE IF NOT EXISTS import_runs (
    id INTEGER PRIMARY KEY,
    logical_source TEXT NOT NULL,
    source_path TEXT NOT NULL,
    source_schema TEXT NOT NULL,
    started_utc TEXT NOT NULL,
    committed_utc TEXT,
    status TEXT NOT NULL,
    detail TEXT,
    requests_inserted INTEGER NOT NULL DEFAULT 0,
    requests_updated INTEGER NOT NULL DEFAULT 0,
    requests_unchanged INTEGER NOT NULL DEFAULT 0,
    requests_conflicted INTEGER NOT NULL DEFAULT 0,
    requests_stale INTEGER NOT NULL DEFAULT 0,
    requests_rejected INTEGER NOT NULL DEFAULT 0,
    rollups_snapshotted INTEGER NOT NULL DEFAULT 0,
    rollups_conflicted INTEGER NOT NULL DEFAULT 0,
    net_input_tokens TEXT NOT NULL DEFAULT '0',
    net_output_tokens TEXT NOT NULL DEFAULT '0',
    net_cache_write_tokens TEXT NOT NULL DEFAULT '0',
    net_cache_read_tokens TEXT NOT NULL DEFAULT '0',
    import_revision INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS ccs_daily_usage (
    id INTEGER PRIMARY KEY,
    logical_source TEXT NOT NULL,
    day TEXT NOT NULL,
    source_tz TEXT NOT NULL,
    app TEXT NOT NULL,
    provider_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    request_model TEXT NOT NULL DEFAULT '',
    pricing_model TEXT NOT NULL DEFAULT '',
    request_count INTEGER NOT NULL,
    input_tokens TEXT NOT NULL,
    output_tokens TEXT NOT NULL,
    cache_write_tokens TEXT NOT NULL,
    cache_read_tokens TEXT NOT NULL,
    input_semantics INTEGER NOT NULL,
    source_cost_usd TEXT,
    import_run_id INTEGER,
    revision INTEGER NOT NULL DEFAULT 1,
    UNIQUE(logical_source, day, source_tz, app, provider_id, model, request_model, pricing_model)
);
CREATE INDEX IF NOT EXISTS idx_ccs_daily_day ON ccs_daily_usage(day, app, model);
`
