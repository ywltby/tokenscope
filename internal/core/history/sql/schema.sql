CREATE TABLE IF NOT EXISTS history_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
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
    parser_revision INTEGER NOT NULL,
    cache_write_5m TEXT,
    cache_write_1h TEXT,
    model_missing INTEGER NOT NULL DEFAULT 0,
    cwd_evidence TEXT NOT NULL DEFAULT '',
    source_updated_ms INTEGER NOT NULL DEFAULT 0,
    observed_requests INTEGER NOT NULL DEFAULT 0 CHECK (observed_requests >= 0),
    request_usage TEXT NOT NULL DEFAULT '',
    speed_tier TEXT NOT NULL DEFAULT '',
    reasoning_effort TEXT NOT NULL DEFAULT '',
    effort_from_ccs INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS mimo_source_signatures (
    request_key TEXT NOT NULL,
    source_key TEXT NOT NULL,
    signature TEXT NOT NULL,
    PRIMARY KEY(request_key, source_key, signature)
);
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
CREATE INDEX IF NOT EXISTS idx_usage_time
    ON usage_events(ts_seconds, ts_nanos, id);
CREATE INDEX IF NOT EXISTS idx_usage_app_time
    ON usage_events(app, ts_seconds, ts_nanos, id);
CREATE INDEX IF NOT EXISTS idx_usage_project_time
    ON usage_events(project_key, ts_seconds, ts_nanos, id);
CREATE INDEX IF NOT EXISTS idx_usage_model_time
    ON usage_events(model_identity, ts_seconds, ts_nanos, id);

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
    UNIQUE(logical_source, day, app, provider_id, model, request_model, pricing_model)
);
CREATE INDEX IF NOT EXISTS idx_ccs_daily_day ON ccs_daily_usage(day, app, model);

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
    reasoning_effort TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (event_id, source_file)
);
