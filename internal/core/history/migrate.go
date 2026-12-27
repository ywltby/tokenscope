package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

const (
	SchemaVersion    = 15
	ParserRevision   = 3
	IdentityRevision = 1
)

const (
	migrationBudget = 2 * time.Second
	maxEventIDKey   = "max_event_id"
)

// migrate runs with the caller's per-path first-open lock already held.
// Upgrades make a recoverable backup before they take an immediate transaction.
func migrate(ctx context.Context, db *sql.DB, path string) error {
	return migrateAt(ctx, db, path, time.Now)
}

func migrateAt(ctx context.Context, db *sql.DB, path string, clock func() time.Time) error {
	if err := migrateHistory(ctx, db, path, clock); err != nil {
		return fmt.Errorf("历史库迁移失败（保留 %s，不执行删表重建）：%w", path, err)
	}
	return nil
}

func migrateHistory(ctx context.Context, db *sql.DB, path string, clock func() time.Time) error {
	var current int64
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return err
	}
	if current > SchemaVersion {
		return fmt.Errorf("历史库结构版本 %d 高于支持的 %d，请使用较新版本打开", current, SchemaVersion)
	}
	if current == SchemaVersion {
		// Normal reopen is read-only apart from connection initialization.
		// Do not take a writer lock merely to check complete metadata.
		var present int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM history_meta
WHERE key IN ('generation','parser_revision','identity_revision','created_utc','max_event_id')`).Scan(&present); err != nil {
			return err
		}
		if present == 5 {
			return nil
		}
	}
	if current > 0 && current < SchemaVersion {
		if err := backupBeforeUpgrade(ctx, db, path, current); err != nil {
			return err
		}
	}

	// sqliteengine's writer connector binds default transactions to BEGIN
	// IMMEDIATE. The user_version changes are part of this same transaction.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, ddl := range schemaMigrations {
		version := i + 1
		if int64(version) <= current {
			continue
		}
		switch version {
		case 4:
			// Remember ids even when the subsequent Codex deduplication
			// deletes the row with the largest assigned id.
			err = migrationPreserveHighWater(ctx, tx)
			if err == nil {
				_, err = tx.ExecContext(ctx, ddl)
			}
		case 5:
			err = ensureEventColumns(ctx, tx, "cache_write_5m TEXT", "cache_write_1h TEXT")
		case 13:
			err = ensureEventColumns(ctx, tx, "codex_speed_tier TEXT NOT NULL DEFAULT ''", "codex_reasoning_effort TEXT NOT NULL DEFAULT ''")
		case 12:
			err = ensureEventColumns(ctx, tx, "request_usage TEXT NOT NULL DEFAULT ''")
			if err == nil {
				// The previous synthetic label carried no request ID. A replay
				// of the transcript can supply the original IDs after migration.
				_, err = tx.ExecContext(ctx, `UPDATE usage_events SET model_raw='unknown', model_identity='unknown'
					WHERE app IN ('qoder','qoder-cn') AND model_missing=1 AND model_raw='<mixed>'`)
			}
		case 11:
			err = ensureEventColumns(ctx, tx, "observed_requests INTEGER NOT NULL DEFAULT 0 CHECK (observed_requests >= 0)")
		case 9:
			if _, err = tx.ExecContext(ctx, ddl); err == nil && current >= 7 {
				err = restoreMiMoWorkspaces(ctx, tx)
			}
		case 7:
			err = ensureEventColumns(ctx, tx, "model_missing INTEGER NOT NULL DEFAULT 0", "cwd_evidence TEXT NOT NULL DEFAULT ''", "source_updated_ms INTEGER NOT NULL DEFAULT 0")
			if err == nil {
				_, err = tx.ExecContext(ctx, ddl)
			}
		default:
			_, err = tx.ExecContext(ctx, ddl)
		}
		if err != nil {
			return fmt.Errorf("执行 v%d 迁移：%w", version, err)
		}
		// SQLite PRAGMA values cannot be bound. This integer comes only
		// from the fixed migration sequence above, not external input.
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version="+strconv.Itoa(version)); err != nil {
			return fmt.Errorf("标记历史库 v%d：%w", version, err)
		}
	}
	now := clock().UTC().Format(time.RFC3339Nano)
	for _, kv := range [][2]string{
		{"generation", "0"},
		{"parser_revision", strconv.Itoa(ParserRevision)},
		{"identity_revision", strconv.Itoa(IdentityRevision)},
		{"created_utc", now},
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO history_meta(key,value) VALUES(?,?)
ON CONFLICT(key) DO NOTHING`, kv[0], kv[1]); err != nil {
			return err
		}
	}
	if err := migrationPreserveHighWater(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func backupBeforeUpgrade(ctx context.Context, db *sql.DB, path string, version int64) error {
	target := strings.TrimSuffix(path, filepath.Ext(path)) + ".db.backup-v" + strconv.FormatInt(version, 10)
	if _, err := os.Lstat(target); err == nil {
		if migrationBackupUsable(ctx, path, target, version) {
			return nil
		}
		return fmt.Errorf("升级前备份 %s 已存在但不是可用的 v%d 副本，不覆盖原备份", target, version)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("检查升级前备份 %s：%w", target, err)
	}
	if err := sqliteengine.VacuumInto(ctx, db, target); err != nil {
		// Another process may have finished the same backup just after
		// our existence check. Do not overwrite a recoverable copy.
		if migrationBackupUsable(ctx, path, target, version) {
			return nil
		}
		return fmt.Errorf("升级前备份失败（目标 %s）：%w", target, err)
	}
	return nil
}

func migrationBackupUsable(ctx context.Context, source, target string, version int64) bool {
	info, err := os.Lstat(target)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	original, err := os.Stat(source)
	if err != nil || os.SameFile(original, info) {
		// A pathname alias cannot be a recovery copy.
		return false
	}
	backup, err := sqliteengine.OpenReadOnly(target, migrationBudget)
	if err != nil {
		return false
	}
	defer backup.Close()
	var v int64
	var objects int
	return backup.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v) == nil && v == version &&
		backup.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_schema").Scan(&objects) == nil
}

func ensureEventColumns(ctx context.Context, tx *sql.Tx, columns ...string) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info(usage_events)")
	if err != nil {
		return err
	}
	defer rows.Close()
	presence := make(map[string]bool)
	for rows.Next() {
		var ordinal, notNull, primaryKey int
		var name, affinity string
		var value sql.NullString
		if err := rows.Scan(&ordinal, &name, &affinity, &notNull, &value, &primaryKey); err != nil {
			return err
		}
		presence[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, column := range columns {
		name, _, _ := strings.Cut(column, " ")
		if !presence[name] {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE usage_events ADD COLUMN "+column); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrationPreserveHighWater(ctx context.Context, tx *sql.Tx) error {
	var highest int64
	var saved sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT MAX(id) FROM usage_events),0),
   (SELECT value FROM history_meta WHERE key=?)`, maxEventIDKey).Scan(&highest, &saved); err != nil {
		return err
	}
	var current int64
	if saved.Valid {
		parsed, err := strconv.ParseInt(saved.String, 10, 64)
		if err != nil {
			return fmt.Errorf("历史库事件 ID 高水位无效：%w", err)
		}
		if parsed < 0 {
			return errors.New("历史库事件 ID 高水位不能为负数")
		}
		current = parsed
	}
	high := max(highest, current)
	if saved.Valid && current == high {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO history_meta(key,value) VALUES(?,?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value`, maxEventIDKey, strconv.FormatInt(high, 10))
	return err
}

var schemaMigrations = [...]string{schemaV1, schemaV2, schemaV3, schemaV4, "", schemaV6, schemaV7, schemaV8, schemaV9, schemaV10, "", "", "", schemaV14, schemaV15}

const schemaV15 = `
CREATE TABLE IF NOT EXISTS opencode_session_totals (
    session_id TEXT PRIMARY KEY NOT NULL,
    source_file TEXT NOT NULL,
    input_tokens TEXT NOT NULL,
    output_tokens TEXT NOT NULL,
    cache_write_tokens TEXT NOT NULL,
    cache_read_tokens TEXT NOT NULL,
    blocked INTEGER NOT NULL CHECK (blocked IN (0,1))
);
CREATE INDEX IF NOT EXISTS idx_opencode_session
    ON usage_events(session_id) WHERE app='opencode';
`

const schemaV14 = `
ALTER TABLE usage_events RENAME COLUMN codex_speed_tier TO speed_tier;
ALTER TABLE usage_events RENAME COLUMN codex_reasoning_effort TO reasoning_effort;
ALTER TABLE usage_events ADD COLUMN effort_from_ccs INTEGER NOT NULL DEFAULT 0;
ALTER TABLE event_file_observations ADD COLUMN reasoning_effort TEXT NOT NULL DEFAULT '';
`

// The migration SQL follows the v0.11.0 Rust history.rs (566b266). Do
// not collapse the data migrations into the final sqlc reference DDL.

const schemaV1 = `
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

const schemaV2 = `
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

// Keep v3/v4 grouping byte-for-byte compatible with model.CodexUsageAlias.
// The v4 loser join uses this value as a key, before normal replay is possible.
const migratedCodexAlias = `(CASE WHEN instr(e.session_id, '|') OR instr(e.model_raw, '|')
    THEN 'v2:' || lower(hex(e.session_id)) || ':' || lower(hex(e.model_raw))
    ELSE e.session_id || '|' || e.model_raw END)
    || '|' || e.input_tokens || '|' || e.output_tokens
    || '|' || e.cache_write_tokens || '|' || e.cache_read_tokens`

const schemaV3 = `
CREATE TABLE ccs_daily_usage_v3 (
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
    UNIQUE(logical_source, day, app, provider_id, model, request_model, pricing_model)
);
INSERT INTO ccs_daily_usage_v3(logical_source, day, source_tz, app, provider_id, model,
    request_model, pricing_model, request_count, input_tokens, output_tokens,
    cache_write_tokens, cache_read_tokens, input_semantics, source_cost_usd,
    import_run_id, revision)
SELECT logical_source, day, source_tz, app, provider_id, model, request_model, pricing_model,
    request_count, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens,
    input_semantics, source_cost_usd, import_run_id, revision
FROM ccs_daily_usage c
WHERE c.id = (
    SELECT MIN(c2.id) FROM ccs_daily_usage c2
    WHERE c2.logical_source = c.logical_source AND c2.day = c.day AND c2.app = c.app
      AND c2.provider_id = c.provider_id AND c2.model = c.model
      AND c2.request_model = c.request_model AND c2.pricing_model = c.pricing_model
);
DROP TABLE ccs_daily_usage;
ALTER TABLE ccs_daily_usage_v3 RENAME TO ccs_daily_usage;
CREATE INDEX IF NOT EXISTS idx_ccs_daily_day ON ccs_daily_usage(day, app, model);
UPDATE usage_events SET observed_at_seconds = ts_seconds, observed_at_nanos = ts_nanos,
    -- observed_at_utc 与运行期写入同格式（RFC3339，jiff Timestamp Display）；
    -- 亚秒不进 utc 文本（真值保留在 observed_at_nanos），迁移纯 SQL 不做逐行分支。
    observed_at_utc = strftime('%Y-%m-%dT%H:%M:%SZ', ts_seconds, 'unixepoch');
INSERT INTO event_aliases(event_id, app, identity_scheme, identity_value, created_generation)
SELECT e.id, 'codex', 'codex-usage',
       ` + migratedCodexAlias + `,
       0
FROM usage_events e
WHERE e.app = 'codex'
  AND COALESCE(e.session_id, '') <> ''
  AND e.model_raw <> ''
  AND NOT EXISTS (
      SELECT 1 FROM event_aliases x
      WHERE x.event_id = e.id AND x.identity_scheme = 'codex-usage')
  AND (
      SELECT COUNT(*) FROM usage_events g
      WHERE g.app = 'codex' AND COALESCE(g.session_id, '') <> '' AND g.model_raw <> ''
        AND g.session_id = e.session_id AND g.model_raw = e.model_raw
        AND g.input_tokens = e.input_tokens AND g.output_tokens = e.output_tokens
        AND g.cache_write_tokens = e.cache_write_tokens
        AND g.cache_read_tokens = e.cache_read_tokens
  ) = 1
  AND NOT EXISTS (
      SELECT 1 FROM event_aliases y
      WHERE y.app = 'codex' AND y.identity_scheme = 'codex-usage'
        AND y.identity_value = ` + migratedCodexAlias + `
  );
`

const schemaV4 = `
CREATE TEMP TABLE v4_keeper AS
SELECT id AS keeper_id,
       ` + migratedCodexAlias + ` AS grp
FROM (
    SELECT id, session_id, model_raw, input_tokens, output_tokens,
           cache_write_tokens, cache_read_tokens,
           ROW_NUMBER() OVER (
               PARTITION BY session_id, model_raw, input_tokens, output_tokens,
                            cache_write_tokens, cache_read_tokens
               ORDER BY origin_rank DESC, ts_seconds ASC, ts_nanos ASC, id ASC
           ) AS rn
    FROM usage_events
    WHERE app = 'codex' AND COALESCE(session_id, '') <> '' AND model_raw <> ''
) AS e
WHERE rn = 1;

CREATE TEMP TABLE v4_loser AS
SELECT e.id,
       ` + migratedCodexAlias + ` AS grp
FROM usage_events e
WHERE e.app = 'codex' AND COALESCE(e.session_id, '') <> '' AND e.model_raw <> ''
  AND NOT EXISTS (SELECT 1 FROM v4_keeper k WHERE k.keeper_id = e.id)
  AND EXISTS (
      SELECT 1 FROM usage_events g
      WHERE g.app = 'codex' AND g.id <> e.id
        AND COALESCE(g.session_id, '') = e.session_id AND g.model_raw = e.model_raw
        AND g.input_tokens = e.input_tokens AND g.output_tokens = e.output_tokens
        AND g.cache_write_tokens = e.cache_write_tokens
        AND g.cache_read_tokens = e.cache_read_tokens
  );

UPDATE event_aliases
SET event_id = (SELECT k.keeper_id FROM v4_loser l JOIN v4_keeper k ON k.grp = l.grp
                WHERE l.id = event_aliases.event_id)
WHERE event_id IN (SELECT id FROM v4_loser);

UPDATE event_origins
SET event_id = (SELECT k.keeper_id FROM v4_loser l JOIN v4_keeper k ON k.grp = l.grp
                WHERE l.id = event_origins.event_id)
WHERE event_id IN (SELECT id FROM v4_loser);

DELETE FROM usage_events WHERE id IN (SELECT id FROM v4_loser);

INSERT INTO event_aliases(event_id, app, identity_scheme, identity_value, created_generation)
SELECT k.keeper_id, 'codex', 'codex-usage', k.grp, 0
FROM v4_keeper k
WHERE NOT EXISTS (
      SELECT 1 FROM event_aliases a
      WHERE a.event_id = k.keeper_id AND a.identity_scheme = 'codex-usage')
  AND NOT EXISTS (
      SELECT 1 FROM event_aliases a
      WHERE a.app = 'codex' AND a.identity_scheme = 'codex-usage'
        AND a.identity_value = k.grp);

DROP TABLE v4_loser;
DROP TABLE v4_keeper;
`

const schemaV10 = `
CREATE TABLE IF NOT EXISTS antigravity_ide_groups (
    cascade_id TEXT NOT NULL,
    trajectory_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    group_index INTEGER NOT NULL,
    level TEXT NOT NULL,
    PRIMARY KEY(cascade_id, trajectory_id, kind, group_index)
);
CREATE TABLE IF NOT EXISTS antigravity_ide_group_responses (
    cascade_id TEXT NOT NULL,
    trajectory_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    group_index INTEGER NOT NULL,
    response_id TEXT NOT NULL,
    PRIMARY KEY(cascade_id, trajectory_id, kind, group_index, response_id)
);
`

const schemaV9 = `
CREATE TABLE IF NOT EXISTS mimo_source_signatures (
    request_key TEXT NOT NULL,
    source_key TEXT NOT NULL,
    signature TEXT NOT NULL,
    PRIMARY KEY(request_key, source_key, signature)
);
`

const schemaV8 = `
CREATE TABLE IF NOT EXISTS mimo_import_signatures (
    request_key TEXT NOT NULL,
    signature TEXT NOT NULL,
    PRIMARY KEY(request_key, signature)
);
CREATE TABLE IF NOT EXISTS mimo_workspaces (
    source_key TEXT PRIMARY KEY,
    request_key TEXT NOT NULL,
    source_id TEXT NOT NULL,
    session_id TEXT NOT NULL,
    record_id TEXT NOT NULL,
    actor_scope TEXT NOT NULL,
    created_ms INTEGER NOT NULL,
    updated_ms INTEGER NOT NULL,
    zero_base TEXT NOT NULL,
    zero_cwd TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mimo_workspace_session
    ON mimo_workspaces(source_id, session_id, created_ms, record_id);
INSERT OR IGNORE INTO mimo_import_signatures(request_key,signature)
SELECT request_key,signature FROM mimo_observations WHERE state='import' AND signature<>'';
`

const schemaV7 = `
CREATE TABLE IF NOT EXISTS mimo_observations (
    request_key TEXT NOT NULL,
    source_key TEXT NOT NULL,
    signature TEXT NOT NULL,
    state TEXT NOT NULL,
    verified_usage TEXT NOT NULL,
    directory_scope TEXT NOT NULL,
    cwd_message_id TEXT NOT NULL,
    cwd_created_ms INTEGER NOT NULL,
    root_message_id TEXT NOT NULL,
    root_created_ms INTEGER NOT NULL,
    pending_count INTEGER NOT NULL,
    PRIMARY KEY (request_key, source_key)
);
CREATE INDEX IF NOT EXISTS idx_mimo_directory_scope
    ON mimo_observations(directory_scope, request_key);
CREATE TABLE IF NOT EXISTS mimo_session_directories (
    source_id TEXT NOT NULL,
    session_id TEXT NOT NULL,
    directory TEXT NOT NULL,
    PRIMARY KEY (source_id, session_id)
);
`

const schemaV6 = `
CREATE TABLE IF NOT EXISTS event_file_observations (
    event_id INTEGER NOT NULL REFERENCES usage_events(id),
    app TEXT NOT NULL,
    source_file TEXT NOT NULL,
    event_key TEXT NOT NULL,
    ts_seconds INTEGER NOT NULL,
    ts_nanos INTEGER NOT NULL CHECK (ts_nanos BETWEEN 0 AND 999999999),
    model_raw TEXT NOT NULL,
    model_identity TEXT NOT NULL,
    project_key TEXT,
    session_initial_cwd TEXT,
    event_cwd TEXT,
    input_tokens TEXT NOT NULL,
    output_tokens TEXT NOT NULL,
    cache_write_tokens TEXT NOT NULL,
    cache_read_tokens TEXT NOT NULL,
    cache_write_5m TEXT,
    cache_write_1h TEXT,
    parser_revision INTEGER NOT NULL,
    PRIMARY KEY (event_id, source_file)
);
INSERT INTO history_meta(key, value)
SELECT 'max_event_id', CAST(COALESCE(MAX(id), 0) AS TEXT) FROM usage_events WHERE true
ON CONFLICT(key) DO NOTHING;
`
