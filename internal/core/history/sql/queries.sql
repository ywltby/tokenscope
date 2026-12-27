-- name: GetMeta :one
SELECT value FROM history_meta WHERE key = ?;

-- name: UpsertMeta :exec
INSERT INTO history_meta (key, value) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value;

-- name: DeleteMeta :exec
DELETE FROM history_meta WHERE key = ?;

-- name: ListMetaAfter :many
SELECT key, value FROM history_meta
WHERE key > sqlc.arg(after_key)
ORDER BY key
LIMIT sqlc.arg(batch_size);

-- name: HasStoredUsage :one
SELECT EXISTS(SELECT 1 FROM usage_events) OR EXISTS(SELECT 1 FROM ccs_daily_usage);

-- name: LoadDashboard :one
SELECT value FROM history_meta
WHERE key = 'dashboard_summary' AND length(CAST(value AS BLOB)) <= CAST(sqlc.arg(max_bytes) AS INTEGER);

-- name: StoreDashboard :exec
INSERT INTO history_meta(key, value)
SELECT 'dashboard_summary', sqlc.arg(payload) FROM history_meta AS current_gen
WHERE current_gen.key = 'generation' AND current_gen.value = sqlc.arg(generation)
ON CONFLICT(key) DO UPDATE SET value = excluded.value
WHERE history_meta.value <> excluded.value;

-- name: DashboardPage :many
SELECT id, ts_seconds, ts_nanos, record_id FROM usage_events
WHERE app IN (SELECT value FROM json_each(CAST(sqlc.arg(apps) AS TEXT)))
  AND (app = 'claude-code' OR origin_rank >= 1)
  AND (ts_seconds, ts_nanos) <= (sqlc.arg(before_second), sqlc.arg(before_nanos))
  AND ((ts_seconds, ts_nanos) < (sqlc.arg(before_second), sqlc.arg(before_nanos))
    OR coalesce(record_id, '') < CAST(sqlc.arg(last_record) AS TEXT)
    OR (coalesce(record_id, '') = CAST(sqlc.arg(last_record) AS TEXT) AND id > sqlc.arg(last_id)))
ORDER BY ts_seconds DESC, ts_nanos DESC, coalesce(record_id, '') DESC, id ASC
LIMIT sqlc.arg(page_size);

-- name: ScanEventsPage :many
SELECT * FROM usage_events
WHERE app IN (SELECT value FROM json_each(CAST(sqlc.arg(apps) AS TEXT)))
  AND (app = 'claude-code' OR origin_rank >= 1)
  AND ts_seconds >= sqlc.arg(window_start) AND ts_seconds <= sqlc.arg(window_end)
  AND (ts_seconds, ts_nanos, id) > (sqlc.arg(after_second), sqlc.arg(after_nanos), sqlc.arg(after_id))
ORDER BY ts_seconds, ts_nanos, id
LIMIT sqlc.arg(batch_size);

-- name: GetEvent :one
SELECT * FROM usage_events WHERE id = ?;

-- name: CountEventsForApp :one
SELECT COUNT(*) FROM usage_events WHERE app = ?;

-- name: CountSessionRequests :one
SELECT CAST(COALESCE(SUM(MAX(1, observed_requests)), 0) AS INTEGER) FROM usage_events WHERE app = ?;

-- name: CountStoredEvents :one
SELECT COUNT(*) FROM usage_events;

-- name: ScanQueryRowIndex :many
SELECT id, ts_seconds, ts_nanos, record_id FROM usage_events
WHERE app IN (SELECT value FROM json_each(CAST(sqlc.arg(apps) AS TEXT)))
  AND (app = 'claude-code' OR origin_rank >= 1)
  AND ts_seconds >= sqlc.arg(window_start) AND ts_seconds <= sqlc.arg(window_end)
  AND (ts_seconds, ts_nanos, id) > (sqlc.arg(after_second), sqlc.arg(after_nanos), sqlc.arg(after_id))
ORDER BY ts_seconds, ts_nanos, id
LIMIT sqlc.arg(batch_size);

-- name: FetchQueryEvents :many
SELECT * FROM usage_events WHERE id IN (sqlc.slice('ids')) LIMIT 256;

-- name: FetchQuerySummary :many
SELECT id, app, ts_seconds, ts_nanos, model_raw, model_missing, observed_requests, request_usage, project_key, input_tokens, output_tokens,
  cache_write_tokens, cache_read_tokens, cache_write_5m, cache_write_1h
FROM usage_events WHERE id IN (sqlc.slice('ids')) LIMIT 256;

-- name: ScanDashboard :many
SELECT id, app, ts_seconds, ts_nanos, record_id, model_raw, model_missing, observed_requests, request_usage, project_key,
  input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, cache_write_5m, cache_write_1h
FROM usage_events
WHERE app IN (SELECT value FROM json_each(CAST(sqlc.arg(apps) AS TEXT)))
  AND (app = 'claude-code' OR origin_rank >= 1)
  AND (ts_seconds, ts_nanos, id) < (sqlc.arg(before_second), sqlc.arg(before_nanos), sqlc.arg(before_id))
ORDER BY ts_seconds DESC, ts_nanos DESC, id DESC
LIMIT 256;

-- name: DistinctQueryModelIdentities :many
SELECT DISTINCT model_identity FROM usage_events
WHERE app IN (SELECT value FROM json_each(CAST(sqlc.arg(apps) AS TEXT)))
  AND (app = 'claude-code' OR origin_rank >= 1)
  AND (sqlc.narg(model_after) IS NULL OR model_identity > sqlc.narg(model_after))
ORDER BY model_identity
LIMIT 256;

-- name: FindEventByKey :one
SELECT id FROM usage_events WHERE event_key = ?;

-- name: FindEventByAlias :one
SELECT event_id FROM event_aliases WHERE app = sqlc.arg(app)
  AND identity_scheme = sqlc.arg(scheme) AND identity_value = sqlc.arg(value);

-- name: MiMoObservations :many
SELECT * FROM mimo_observations WHERE request_key = ? ORDER BY source_key;

-- name: MiMoImportsForRequests :many
SELECT request_key, source_key, signature FROM mimo_observations
WHERE state = 'import' AND request_key IN (sqlc.slice('request_keys'));

-- name: MiMoExcludedSignatures :many
SELECT request_key,signature FROM mimo_import_signatures WHERE request_key IN (sqlc.slice('keys'));

-- name: RememberMiMoProjection :exec
INSERT OR IGNORE INTO mimo_source_signatures(request_key,source_key,signature) VALUES (?,?,?);

-- name: PastMiMoProjections :many
SELECT signature FROM mimo_source_signatures WHERE request_key=? AND source_key=?;

-- name: RememberMiMoImport :exec
INSERT OR IGNORE INTO mimo_import_signatures(request_key,signature) VALUES (?,?);

-- name: MiMoPriorEvidence :many
SELECT o.source_key, o.state, o.verified_usage, e.source_updated_ms, w.updated_ms AS zero_updated_ms
FROM mimo_observations o
LEFT JOIN usage_events e ON e.event_key=o.source_key AND e.app='mimo'
LEFT JOIN mimo_workspaces w ON w.source_key=o.source_key AND w.zero_cwd<>''
WHERE o.request_key IN (sqlc.slice('requests')) AND o.source_key IN (sqlc.slice('sources'));

-- name: PutMiMoWorkspace :execrows
INSERT INTO mimo_workspaces(source_key,request_key,source_id,session_id,record_id,actor_scope,created_ms,updated_ms,zero_base,zero_cwd)
VALUES (?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(source_key) DO UPDATE SET actor_scope=excluded.actor_scope,created_ms=excluded.created_ms, updated_ms=excluded.updated_ms, zero_base=excluded.zero_base, zero_cwd=excluded.zero_cwd
WHERE (actor_scope,created_ms,updated_ms,zero_base,zero_cwd)
<> (excluded.actor_scope,excluded.created_ms,excluded.updated_ms,excluded.zero_base,excluded.zero_cwd);

-- name: MiMoWorkspace :one
SELECT * FROM mimo_workspaces WHERE source_key=?;

-- name: RemoveMiMoZero :exec
DELETE FROM mimo_observations WHERE request_key=? AND source_key=? AND state='zero';

-- name: RemoveMiMoWorkspace :exec
DELETE FROM mimo_workspaces WHERE source_key=?;

-- name: CountMiMoWorkspaces :one
SELECT COUNT(*) FROM mimo_workspaces WHERE source_id=? AND session_id=?;

-- name: MiMoSessionWorkspaces :many
SELECT w.*, o.cwd_message_id, o.root_message_id, e.id AS event_id, e.event_cwd, e.cwd_evidence
FROM mimo_workspaces w JOIN mimo_observations o ON o.source_key=w.source_key AND o.request_key=w.request_key
LEFT JOIN usage_events e ON e.event_key=w.source_key
WHERE w.source_id=? AND w.session_id=? AND (w.created_ms,w.record_id) > (sqlc.arg(after_ms),CAST(sqlc.arg(after_id) AS TEXT))
ORDER BY w.created_ms,w.record_id LIMIT 256;

-- name: MiMoObservationSignature :one
SELECT signature FROM mimo_observations WHERE request_key = ? AND source_key = ?;

-- name: ReadMiMoDirectories :many
SELECT o.request_key, o.signature, e.record_id, e.ts_seconds, e.ts_nanos, e.event_cwd,
 w.record_id AS zero_id, w.created_ms AS zero_ms, w.zero_base, w.zero_cwd
FROM mimo_observations o
LEFT JOIN usage_events e ON e.event_key = o.source_key
LEFT JOIN mimo_workspaces w ON w.source_key = o.source_key
WHERE o.directory_scope = sqlc.arg(directory_scope) AND o.request_key > sqlc.arg(after_key)
  AND ((o.state <> 'import' AND e.app = 'mimo' AND e.cwd_evidence = 'direct') OR
       (o.state <> 'import' AND w.zero_cwd <> ''))
ORDER BY o.request_key LIMIT 256;

-- name: ReadMiMoSessionDirectory :one
SELECT directory FROM mimo_session_directories WHERE source_id = ? AND session_id = ?;

-- name: PutMiMoSessionDirectory :execrows
INSERT INTO mimo_session_directories(source_id, session_id, directory) VALUES (?, ?, ?)
ON CONFLICT(source_id, session_id) DO UPDATE SET directory = excluded.directory
WHERE directory <> excluded.directory;

-- name: PutMiMoObservation :exec
INSERT INTO mimo_observations(request_key, source_key, signature, state, verified_usage, directory_scope,
 cwd_message_id, cwd_created_ms, root_message_id, root_created_ms, pending_count)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(request_key, source_key) DO UPDATE SET
 signature=excluded.signature, state=excluded.state, verified_usage=excluded.verified_usage,
 directory_scope=excluded.directory_scope,
 cwd_message_id=excluded.cwd_message_id, cwd_created_ms=excluded.cwd_created_ms,
 root_message_id=excluded.root_message_id, root_created_ms=excluded.root_created_ms,
 pending_count=excluded.pending_count;

-- name: FindEventByOrigin :one
SELECT event_id FROM event_origins WHERE origin_kind = sqlc.arg(kind) AND origin_key = sqlc.arg(origin_key);

-- name: CountCodexProofs :one
SELECT
  (SELECT COUNT(*) FROM event_aliases a WHERE a.event_id = sqlc.arg(event_id)) AS aliases,
  (SELECT COUNT(*) FROM event_origins o WHERE o.event_id = sqlc.arg(event_id)) AS origins,
  (SELECT COUNT(*) FROM event_origins f WHERE f.event_id = sqlc.arg(event_id)
     AND (app <> 'codex' OR origin_kind <> 'native_file' OR import_run_id IS NOT NULL
          OR source_cost_usd IS NOT NULL OR pricing_model IS NOT NULL OR source_model_raw IS NOT NULL)) AS foreign_origins;

-- name: FindOldCodexModelCandidates :many
SELECT id FROM usage_events
WHERE app = 'codex' AND origin_rank = 1 AND parser_revision < 2
  AND session_id = sqlc.narg(session_id) AND ts_seconds = sqlc.arg(ts_seconds) AND ts_nanos = sqlc.arg(ts_nanos)
  AND model_raw <> sqlc.arg(model_raw) AND record_id IS NULL
  AND input_tokens = sqlc.arg(input_tokens) AND output_tokens = sqlc.arg(output_tokens)
  AND cache_write_tokens = sqlc.arg(cache_write_tokens) AND cache_read_tokens = sqlc.arg(cache_read_tokens)
  AND project_key IS sqlc.narg(project_key) AND session_initial_cwd IS sqlc.narg(session_initial_cwd)
  AND event_cwd IS sqlc.narg(event_cwd)
LIMIT 2;

-- name: UpdateCodexModelOnly :exec
UPDATE usage_events
SET model_raw = sqlc.arg(model_raw), model_identity = sqlc.arg(model_identity), parser_revision = sqlc.arg(parser_revision)
WHERE id = sqlc.arg(id);

-- name: SetRequestSettings :exec
UPDATE usage_events
SET speed_tier=sqlc.arg(speed_tier), reasoning_effort=sqlc.arg(reasoning_effort), effort_from_ccs=sqlc.arg(effort_from_ccs)
WHERE id = sqlc.arg(id) AND app IN ('codex','claude-code');

-- name: MaxEventID :one
SELECT CAST(COALESCE(MAX(id), 0) AS INTEGER) FROM usage_events;

-- name: AddEvent :exec
INSERT INTO usage_events (id, event_key, app, ts_seconds, ts_nanos, model_raw, model_identity, identity_revision,
  session_id, record_id, project_key, session_initial_cwd, event_cwd, input_tokens, output_tokens,
  cache_write_tokens, cache_read_tokens, origin_rank, observed_at_utc, observed_at_seconds,
  observed_at_nanos, parser_revision, cache_write_5m, cache_write_1h, model_missing, cwd_evidence, source_updated_ms, observed_requests, request_usage,
  speed_tier, reasoning_effort, effort_from_ccs)
VALUES (sqlc.arg(id), sqlc.arg(event_key), sqlc.arg(app), sqlc.arg(ts_seconds), sqlc.arg(ts_nanos),
  sqlc.arg(model_raw), sqlc.arg(model_identity), sqlc.arg(identity_revision), sqlc.narg(session_id),
  sqlc.narg(record_id), sqlc.narg(project_key), sqlc.narg(session_initial_cwd), sqlc.narg(event_cwd),
  sqlc.arg(input_tokens), sqlc.arg(output_tokens), sqlc.arg(cache_write_tokens), sqlc.arg(cache_read_tokens),
  sqlc.arg(origin_rank), sqlc.arg(observed_at_utc), sqlc.arg(observed_at_seconds), sqlc.arg(observed_at_nanos),
  sqlc.arg(parser_revision), sqlc.narg(cache_write_5m), sqlc.narg(cache_write_1h), sqlc.arg(model_missing), sqlc.arg(cwd_evidence), sqlc.arg(source_updated_ms), sqlc.arg(observed_requests), sqlc.arg(request_usage),
  sqlc.arg(speed_tier), sqlc.arg(reasoning_effort), sqlc.arg(effort_from_ccs));

-- name: UpdateEvent :exec
UPDATE usage_events SET request_usage=sqlc.arg(request_usage), observed_requests=sqlc.arg(observed_requests), model_missing=sqlc.arg(model_missing), cwd_evidence=sqlc.arg(cwd_evidence),
  speed_tier=sqlc.arg(speed_tier), reasoning_effort=sqlc.arg(reasoning_effort), effort_from_ccs=sqlc.arg(effort_from_ccs),
  source_updated_ms=sqlc.arg(source_updated_ms), event_key=sqlc.arg(event_key), ts_seconds=sqlc.arg(ts_seconds), ts_nanos=sqlc.arg(ts_nanos),
  model_raw=sqlc.arg(model_raw), model_identity=sqlc.arg(model_identity),
  identity_revision=sqlc.arg(identity_revision), session_id=sqlc.narg(session_id),
  record_id=sqlc.narg(record_id), project_key=sqlc.narg(project_key), session_initial_cwd=sqlc.narg(session_initial_cwd),
  event_cwd=sqlc.narg(event_cwd), input_tokens=sqlc.arg(input_tokens), output_tokens=sqlc.arg(output_tokens),
  cache_write_tokens=sqlc.arg(cache_write_tokens), cache_read_tokens=sqlc.arg(cache_read_tokens),
  cache_write_5m=sqlc.narg(cache_write_5m), cache_write_1h=sqlc.narg(cache_write_1h),
  origin_rank=sqlc.arg(origin_rank), observed_at_utc=sqlc.arg(observed_at_utc), observed_at_seconds=sqlc.arg(observed_at_seconds),
  observed_at_nanos=sqlc.arg(observed_at_nanos), parser_revision=sqlc.arg(parser_revision)
WHERE id=sqlc.arg(id);

-- name: AddAlias :execrows
INSERT INTO event_aliases (event_id, app, identity_scheme, identity_value, created_generation)
VALUES (sqlc.arg(event_id), sqlc.arg(app), sqlc.arg(scheme), sqlc.arg(value), sqlc.arg(created_generation))
ON CONFLICT(app, identity_scheme, identity_value) DO NOTHING;

-- name: AddOrigin :execrows
INSERT INTO event_origins (event_id, origin_kind, origin_key, app, import_run_id, parser_revision,
  source_model_raw, pricing_model, source_cost_usd, ts_precision_seconds)
VALUES (sqlc.arg(event_id), sqlc.arg(kind), sqlc.arg(origin_key), sqlc.arg(app), sqlc.narg(import_run_id),
  sqlc.arg(parser_revision), sqlc.narg(source_model_raw), sqlc.narg(pricing_model), sqlc.narg(source_cost_usd),
  sqlc.arg(ts_precision_seconds))
ON CONFLICT(origin_kind, origin_key) DO NOTHING;

-- name: ListCodeBuddyOriginKeysBefore :many
SELECT origin_key FROM event_origins INDEXED BY idx_origin_event
WHERE event_id = sqlc.arg(event_id) AND app = 'codebuddy-cli' AND origin_kind = 'native_file'
  AND origin_key >= 'native|codebuddy-cli|' AND origin_key < sqlc.arg(before_key)
ORDER BY origin_key DESC
LIMIT sqlc.arg(page_size);

-- name: ListNativeOriginKeysAfter :many
SELECT origin_key FROM event_origins INDEXED BY idx_origin_event
WHERE event_id = sqlc.arg(event_id) AND app = sqlc.arg(app) AND origin_kind = 'native_file'
  AND origin_key > sqlc.arg(after_key)
ORDER BY origin_key LIMIT sqlc.arg(page_size);

-- name: CountPendingClaudeProxies :one
SELECT COUNT(*) FROM history_meta AS p
JOIN event_aliases AS a ON a.app='claude-code' AND a.identity_scheme='claude-message'
  AND a.identity_value=p.value AND p.key='claude_pending_proxy:' || a.event_id
WHERE p.key GLOB 'claude_pending_proxy:*';

-- These event-local probes run for each message. Without the event index,
-- ORDER BY or GLOB can cause a scan of every Claude alias or proxy instead.
-- name: ListClaudeProxyMessages :many
SELECT identity_value FROM event_aliases INDEXED BY idx_alias_event
WHERE event_id = sqlc.arg(event_id) AND app = 'claude-code' AND identity_scheme = 'claude-message'
ORDER BY identity_value;

-- name: FindClaudeProxyOrigin :one
SELECT origin_key FROM event_origins INDEXED BY idx_origin_event
WHERE event_id = sqlc.arg(event_id) AND origin_kind = 'ccs_request'
  AND origin_key GLOB 'ccs|claude|proxy|*'
ORDER BY id LIMIT 1;

-- name: ClaudeCCSReceipts :many
SELECT o.origin_key, o.source_model_raw, r.id AS batch_id,
  r.requests_inserted, r.requests_updated, r.net_input_tokens, r.net_output_tokens,
  r.net_cache_write_tokens, r.net_cache_read_tokens
FROM event_origins o INDEXED BY idx_origin_event
JOIN import_runs r ON r.id = o.import_run_id
WHERE o.event_id = sqlc.arg(event_id) AND o.app='claude-code' AND o.origin_kind='ccs_request'
  AND r.logical_source='ccs' AND r.status='committed'
ORDER BY o.id;

-- name: ClaudeMessageProxy :one
SELECT o.origin_key, u.origin_rank, u.session_id, u.record_id
FROM event_aliases a
JOIN usage_events u ON u.id=a.event_id
JOIN event_origins o INDEXED BY idx_origin_event ON o.event_id=u.id
WHERE a.app='claude-code' AND a.identity_scheme='claude-message' AND a.identity_value=sqlc.arg(value)
  AND o.origin_kind='ccs_request' AND o.origin_key GLOB 'ccs|claude|proxy|*'
ORDER BY o.id LIMIT 1;

-- name: ClaudeProxyBinding :one
SELECT u.session_id, u.record_id,
  EXISTS (SELECT 1 FROM event_aliases a WHERE a.event_id=u.id AND a.identity_scheme='claude-message') AS claimed
FROM event_origins o JOIN usage_events u ON u.id=o.event_id
WHERE o.origin_kind='ccs_request' AND o.origin_key=sqlc.arg(origin_key) AND u.app='claude-code';

-- name: ClaudeProxyAliasGeneration :one
SELECT a.event_id, a.created_generation
FROM event_aliases a JOIN event_origins o ON o.event_id = a.event_id
WHERE a.app='claude-code' AND a.identity_scheme='claude-message' AND a.identity_value=sqlc.arg(value)
  AND o.app='claude-code' AND o.origin_kind='ccs_request' AND o.origin_key=sqlc.arg(origin_key)
  AND o.source_model_raw=sqlc.arg(model);

-- name: ClaudeProxyBatchWithoutCacheWrites :one
SELECT EXISTS (
  SELECT 1 FROM event_origins o JOIN import_runs r ON r.id=o.import_run_id
  WHERE o.event_id=sqlc.arg(event_id) AND o.app='claude-code'
    AND o.origin_kind='ccs_request' AND o.origin_key=sqlc.arg(origin_key)
    AND r.logical_source='ccs' AND r.status='committed' AND r.requests_inserted>0
    AND r.requests_updated=0 AND r.requests_unchanged=0 AND r.requests_stale=0
    AND r.requests_conflicted=0 AND r.net_cache_write_tokens='0'
    AND NOT EXISTS (SELECT 1 FROM import_runs later WHERE later.id>r.id AND later.requests_updated>0)
) AS verified;

-- name: ClaudeProxyTransferAudit :one
SELECT o.id AS origin_id, r.id AS run_id, r.started_utc, r.source_path,
  (SELECT value FROM history_meta WHERE key='created_utc') AS created,
  CAST(coalesce((SELECT max(id) FROM import_runs WHERE requests_updated>0),0) AS INTEGER) AS last_update
FROM event_origins o JOIN import_runs r ON r.id=o.import_run_id
WHERE o.event_id=sqlc.arg(event_id) AND o.app='claude-code'
  AND o.origin_kind='ccs_request' AND o.origin_key=sqlc.arg(origin_key)
  AND o.source_model_raw=sqlc.arg(model)
  AND r.logical_source='ccs' AND r.status='committed';

-- name: ListEncodedClaudeMessages :many
SELECT identity_value FROM event_aliases INDEXED BY idx_alias_event
WHERE event_id = sqlc.arg(event_id) AND app = 'claude-code' AND identity_scheme = 'claude-message'
  AND identity_value GLOB 'v2:*' AND instr(identity_value, '|') = 0
ORDER BY identity_value;

-- name: ListClaudeCopyAliases :many
SELECT identity_value FROM event_aliases INDEXED BY idx_alias_event
WHERE event_id = sqlc.arg(event_id) AND app = 'claude-code' AND identity_scheme = 'claude-copy'
ORDER BY identity_value;

-- name: CountClaudeLinks :one
SELECT
  (SELECT COUNT(*) FROM event_aliases a WHERE a.event_id = sqlc.arg(event_id)) AS aliases,
  (SELECT COUNT(*) FROM event_aliases m WHERE m.event_id = sqlc.arg(event_id)
    AND m.app='claude-code' AND m.identity_scheme='claude-message') AS messages,
  (SELECT COUNT(*) FROM event_origins o WHERE o.event_id = sqlc.arg(event_id)) AS origins;

-- name: RemoveClaudeCopyAlias :execrows
DELETE FROM event_aliases
WHERE event_id = sqlc.arg(event_id) AND app = 'claude-code'
  AND identity_scheme = 'claude-copy' AND identity_value = sqlc.arg(identity_value);

-- name: RemoveClaudeMessageAlias :execrows
DELETE FROM event_aliases
WHERE event_id = sqlc.arg(event_id) AND app = 'claude-code'
  AND identity_scheme = 'claude-message' AND identity_value = sqlc.arg(identity_value);

-- name: UpgradeClaudeMessageAlias :execrows
UPDATE OR REPLACE event_aliases SET identity_value = sqlc.arg(new_value)
WHERE event_aliases.event_id = sqlc.arg(event_id) AND event_aliases.app = 'claude-code'
  AND event_aliases.identity_scheme = 'claude-message' AND event_aliases.identity_value = sqlc.arg(old_value)
  AND NOT EXISTS (
    SELECT 1 FROM event_aliases other
    WHERE other.app = 'claude-code' AND other.identity_scheme = 'claude-message'
      AND other.identity_value = sqlc.arg(new_value) AND other.event_id <> sqlc.arg(event_id)
  );

-- name: ReadOpenCodeTotal :one
SELECT * FROM opencode_session_totals WHERE session_id = ?;

-- name: PutOpenCodeTotal :exec
INSERT INTO opencode_session_totals(session_id,source_file,input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,blocked)
VALUES (?,?,?,?,?,?,?)
ON CONFLICT(session_id) DO UPDATE SET
    source_file=excluded.source_file, input_tokens=excluded.input_tokens, output_tokens=excluded.output_tokens,
    cache_write_tokens=excluded.cache_write_tokens, cache_read_tokens=excluded.cache_read_tokens, blocked=excluded.blocked;

-- name: ListOpenCodeCompression :many
SELECT * FROM usage_events WHERE app='opencode'
AND (record_id GLOB 'c:*' OR record_id GLOB 'z:*');

-- name: RemoveEventOrigins :exec
DELETE FROM event_origins WHERE event_id = ?;

-- name: RemoveEventAliases :exec
DELETE FROM event_aliases WHERE event_id = ?;

-- name: RemoveEvent :exec
DELETE FROM usage_events WHERE id = ?;

-- name: UpsertObservation :exec
INSERT INTO event_file_observations (event_id, app, source_file, event_key, ts_seconds, ts_nanos, model_raw,
  model_identity, project_key, session_initial_cwd, event_cwd, input_tokens, output_tokens, cache_write_tokens,
  cache_read_tokens, cache_write_5m, cache_write_1h, parser_revision, reasoning_effort)
VALUES (sqlc.arg(event_id), sqlc.arg(app), sqlc.arg(source_file), sqlc.arg(event_key), sqlc.arg(ts_seconds),
  sqlc.arg(ts_nanos), sqlc.arg(model_raw), sqlc.arg(model_identity), sqlc.narg(project_key), sqlc.narg(session_initial_cwd),
  sqlc.narg(event_cwd), sqlc.arg(input_tokens), sqlc.arg(output_tokens), sqlc.arg(cache_write_tokens),
  sqlc.arg(cache_read_tokens), sqlc.narg(cache_write_5m), sqlc.narg(cache_write_1h), sqlc.arg(parser_revision), sqlc.arg(reasoning_effort))
ON CONFLICT(event_id, source_file) DO UPDATE SET event_key=excluded.event_key, ts_seconds=excluded.ts_seconds,
  ts_nanos=excluded.ts_nanos, model_raw=excluded.model_raw, model_identity=excluded.model_identity,
  project_key=excluded.project_key, session_initial_cwd=excluded.session_initial_cwd, event_cwd=excluded.event_cwd,
  input_tokens=excluded.input_tokens, output_tokens=excluded.output_tokens, cache_write_tokens=excluded.cache_write_tokens,
  cache_read_tokens=excluded.cache_read_tokens, cache_write_5m=excluded.cache_write_5m,
  cache_write_1h=excluded.cache_write_1h, parser_revision=excluded.parser_revision, reasoning_effort=excluded.reasoning_effort;

-- name: RemoveOneObservation :execrows
DELETE FROM event_file_observations WHERE event_id=sqlc.arg(event_id) AND source_file=sqlc.arg(source_file)
  AND app=sqlc.arg(app);

-- name: RemoveEventObservations :exec
DELETE FROM event_file_observations WHERE event_id=?;

-- name: ReadEventObservations :many
SELECT * FROM event_file_observations WHERE event_id=? ORDER BY source_file;

-- name: RetargetEventAliases :exec
UPDATE event_aliases SET event_id=sqlc.arg(keeper) WHERE event_id=sqlc.arg(loser);

-- name: RetargetEventOrigins :exec
UPDATE event_origins SET event_id=sqlc.arg(keeper) WHERE event_id=sqlc.arg(loser);

-- name: GetRollupSnapshot :one
SELECT c.id, c.request_count, c.input_tokens, c.output_tokens,
       c.cache_write_tokens, c.cache_read_tokens, c.source_cost_usd,
       c.source_tz, c.revision, i.id AS joined_run_id, i.import_revision AS joined_import_revision
FROM ccs_daily_usage AS c
LEFT JOIN import_runs AS i ON i.id = c.import_run_id
WHERE c.logical_source = sqlc.arg(logical_source) AND c.day = sqlc.arg(day)
  AND c.app = sqlc.arg(app) AND c.provider_id = sqlc.arg(provider_id)
  AND c.model = sqlc.arg(model) AND c.request_model = sqlc.arg(request_model)
  AND c.pricing_model = sqlc.arg(pricing_model);

-- name: InsertRollup :exec
INSERT INTO ccs_daily_usage(logical_source, day, source_tz, app, provider_id,
  model, request_model, pricing_model, request_count, input_tokens, output_tokens,
  cache_write_tokens, cache_read_tokens, input_semantics, source_cost_usd, import_run_id, revision)
VALUES(sqlc.arg(logical_source), sqlc.arg(day), sqlc.arg(source_tz), sqlc.arg(app),
  sqlc.arg(provider_id), sqlc.arg(model), sqlc.arg(request_model), sqlc.arg(pricing_model),
  sqlc.arg(request_count), sqlc.arg(input_tokens), sqlc.arg(output_tokens),
  sqlc.arg(cache_write_tokens), sqlc.arg(cache_read_tokens), sqlc.arg(input_semantics),
  sqlc.narg(source_cost_usd), sqlc.narg(import_run_id), sqlc.arg(revision));

-- name: RestoreRollupPrecision :exec
UPDATE ccs_daily_usage
SET source_cost_usd = sqlc.narg(source_cost_usd), source_tz = sqlc.arg(source_tz)
WHERE id = sqlc.arg(id);

-- name: UpdateRollupTimezone :exec
UPDATE ccs_daily_usage SET source_tz = sqlc.arg(source_tz) WHERE id = sqlc.arg(id);

-- name: ReplaceRollup :exec
UPDATE ccs_daily_usage SET request_count = sqlc.arg(request_count), input_tokens = sqlc.arg(input_tokens),
  output_tokens = sqlc.arg(output_tokens), cache_write_tokens = sqlc.arg(cache_write_tokens),
  cache_read_tokens = sqlc.arg(cache_read_tokens), input_semantics = sqlc.arg(input_semantics),
  source_cost_usd = sqlc.narg(source_cost_usd), revision = sqlc.arg(revision),
  source_tz = sqlc.arg(source_tz), import_run_id = sqlc.narg(import_run_id)
WHERE id = sqlc.arg(id);

-- name: DeleteRollupPrecisionMarker :exec
DELETE FROM history_meta WHERE key = ?;

-- name: InsertImportRun :one
INSERT INTO import_runs(logical_source, source_path, source_schema, started_utc, committed_utc,
  status, detail, import_revision)
VALUES(sqlc.arg(logical_source), sqlc.arg(source_path), sqlc.arg(source_schema), sqlc.arg(started_utc),
  sqlc.narg(committed_utc), sqlc.arg(status), sqlc.narg(detail), sqlc.arg(import_revision))
RETURNING id;

-- name: FinishImportRun :exec
UPDATE import_runs SET requests_inserted = sqlc.arg(requests_inserted), requests_updated = sqlc.arg(requests_updated),
  requests_unchanged = sqlc.arg(requests_unchanged), requests_conflicted = sqlc.arg(requests_conflicted),
  requests_stale = sqlc.arg(requests_stale), rollups_snapshotted = sqlc.arg(rollups_snapshotted),
  rollups_conflicted = sqlc.arg(rollups_conflicted), net_input_tokens = sqlc.arg(net_input_tokens),
  net_output_tokens = sqlc.arg(net_output_tokens), net_cache_write_tokens = sqlc.arg(net_cache_write_tokens),
  net_cache_read_tokens = sqlc.arg(net_cache_read_tokens)
WHERE id = sqlc.arg(id);

-- name: ListStatsRollups :many
SELECT c.logical_source, c.day, c.source_tz, c.app, c.provider_id, c.model, c.request_model,
  c.pricing_model, c.request_count, c.input_tokens, c.output_tokens, c.cache_write_tokens,
  c.cache_read_tokens, c.input_semantics, c.source_cost_usd, i.started_utc AS import_started_utc,
  i.committed_utc AS import_committed_utc, i.import_revision AS joined_import_revision
FROM ccs_daily_usage AS c
LEFT JOIN import_runs AS i ON i.id = c.import_run_id
WHERE c.app = 'claude-code'
ORDER BY c.day, c.app, c.model, c.provider_id;

-- name: FindOverlap :one
SELECT id FROM usage_events
WHERE app=sqlc.arg(app) AND model_identity=sqlc.arg(model_identity)
  AND input_tokens=sqlc.arg(input_tokens) AND output_tokens=sqlc.arg(output_tokens)
  AND cache_write_tokens=sqlc.arg(cache_write_tokens) AND cache_read_tokens=sqlc.arg(cache_read_tokens)
  AND ts_seconds BETWEEN CAST(sqlc.arg(min_second) AS INTEGER) AND CAST(sqlc.arg(max_second) AS INTEGER)
LIMIT 1;

-- name: TransferAlias :exec
UPDATE event_aliases SET event_id=sqlc.arg(keeper)
WHERE app=sqlc.arg(app) AND identity_scheme=sqlc.arg(scheme)
  AND identity_value=sqlc.arg(value) AND event_id=sqlc.arg(previous_owner);

-- name: ReanchorNativePair :execrows
UPDATE usage_events SET event_key=sqlc.arg(winner_key)
WHERE usage_events.id=sqlc.arg(id) AND event_key=sqlc.arg(previous_key) AND origin_rank=1
  AND EXISTS (SELECT 1 FROM event_origins WHERE event_id=sqlc.arg(id)
              AND origin_kind='native_file' AND origin_key=sqlc.arg(winner_key));

-- name: ReplacePairAlias :execrows
UPDATE event_aliases SET identity_value=sqlc.arg(new_value)
WHERE event_id=sqlc.arg(event_id) AND app=sqlc.arg(app)
  AND identity_scheme=sqlc.arg(scheme) AND identity_value=sqlc.arg(old_value);

-- name: TransferOrigin :exec
UPDATE event_origins SET event_id=sqlc.arg(keeper)
WHERE origin_kind=sqlc.arg(kind) AND origin_key=sqlc.arg(origin_key)
  AND event_id=sqlc.arg(previous_owner);

-- name: ReadSourceFile :one
SELECT * FROM source_files
WHERE app=sqlc.arg(app) AND root=sqlc.arg(root) AND path=sqlc.arg(path);

-- name: ScanSourceFilesPage :many
SELECT * FROM source_files
WHERE (sqlc.narg(after_app) IS NULL OR
       (app, root, path) > (sqlc.narg(after_app), sqlc.arg(after_root), sqlc.arg(after_path)))
ORDER BY app, root, path LIMIT sqlc.arg(batch_size);

-- name: ScanSourceRootsPage :many
SELECT DISTINCT root FROM source_files WHERE app=sqlc.arg(app)
  AND (sqlc.narg(after_root) IS NULL OR root > sqlc.narg(after_root))
ORDER BY root LIMIT sqlc.arg(batch_size);

-- name: CountSourceFiles :one
SELECT COUNT(*) FROM source_files;

-- name: UpsertSourceFile :exec
INSERT INTO source_files(app, root, path, fingerprint, size_bytes, mtime_ms, context_revision,
  state, last_seen_utc, last_success_utc, diagnostic, observations, lines_seen, bad_lines, skipped_sidechain,
  skipped_synthetic, skipped_zero_usage, skipped_no_model, ignored_token_usage_record, parsed_events)
VALUES(sqlc.arg(app), sqlc.arg(root), sqlc.arg(path), sqlc.arg(fingerprint), sqlc.arg(size_bytes),
  sqlc.arg(mtime_ms), sqlc.arg(context_revision), 'present', sqlc.narg(last_seen_utc), sqlc.narg(last_success_utc),
  sqlc.narg(diagnostic), 1, sqlc.arg(lines_seen), sqlc.arg(bad_lines), sqlc.arg(skipped_sidechain), sqlc.arg(skipped_synthetic),
  sqlc.arg(skipped_zero_usage), sqlc.arg(skipped_no_model), sqlc.arg(ignored_token_usage_record), sqlc.arg(parsed_events))
ON CONFLICT(app, root, path) DO UPDATE SET
  fingerprint=excluded.fingerprint, size_bytes=excluded.size_bytes, mtime_ms=excluded.mtime_ms,
  context_revision=excluded.context_revision, state='present', last_seen_utc=excluded.last_seen_utc,
  last_success_utc=COALESCE(excluded.last_success_utc,source_files.last_success_utc),
  diagnostic=excluded.diagnostic, observations=source_files.observations+1, lines_seen=excluded.lines_seen,
  bad_lines=excluded.bad_lines, skipped_sidechain=excluded.skipped_sidechain,
  skipped_synthetic=excluded.skipped_synthetic, skipped_zero_usage=excluded.skipped_zero_usage,
  skipped_no_model=excluded.skipped_no_model, ignored_token_usage_record=excluded.ignored_token_usage_record,
  parsed_events=excluded.parsed_events;

-- name: SetSourceFileMissing :execrows
UPDATE source_files SET state='missing', last_seen_utc=sqlc.narg(last_seen_utc)
WHERE app=sqlc.arg(app) AND root=sqlc.arg(root) AND path=sqlc.arg(path);

-- name: SetSourceFileUnreadable :execrows
UPDATE source_files SET state='unreadable', diagnostic=sqlc.narg(diagnostic)
WHERE app=sqlc.arg(app) AND root=sqlc.arg(root) AND path=sqlc.arg(path);

-- name: RetrySourcePath :exec
UPDATE source_files SET fingerprint=''
WHERE app=sqlc.arg(app) AND path=sqlc.arg(path) AND fingerprint<>'';

-- name: ListAntigravityIDEGroupsByCascade :many
SELECT cascade_id, trajectory_id, kind, group_index, level
FROM antigravity_ide_groups
WHERE cascade_id = sqlc.arg(cascade_id)
ORDER BY trajectory_id, kind, group_index;

-- name: ListAntigravityIDEGroupResponsesByCascade :many
SELECT cascade_id, trajectory_id, kind, group_index, response_id
FROM antigravity_ide_group_responses
WHERE cascade_id = sqlc.arg(cascade_id)
ORDER BY trajectory_id, kind, group_index, response_id;

-- name: AddAntigravityIDEGroup :execrows
INSERT INTO antigravity_ide_groups(cascade_id, trajectory_id, kind, group_index, level)
VALUES (sqlc.arg(cascade_id), sqlc.arg(trajectory_id), sqlc.arg(kind), sqlc.arg(group_index), sqlc.arg(level))
ON CONFLICT(cascade_id, trajectory_id, kind, group_index) DO NOTHING;

-- name: AddAntigravityIDEGroupResponse :execrows
INSERT INTO antigravity_ide_group_responses(cascade_id, trajectory_id, kind, group_index, response_id)
VALUES (sqlc.arg(cascade_id), sqlc.arg(trajectory_id), sqlc.arg(kind), sqlc.arg(group_index), sqlc.arg(response_id))
ON CONFLICT(cascade_id, trajectory_id, kind, group_index, response_id) DO NOTHING;

-- name: InvalidateSourceContext :exec
UPDATE source_files SET fingerprint=''
WHERE app=sqlc.arg(app) AND root=sqlc.arg(root) AND path=sqlc.arg(path)
  AND fingerprint<>'' AND (fingerprint<>sqlc.arg(fingerprint) OR context_revision<>sqlc.arg(context_revision));

-- name: DeleteSourceFingerprints :execrows
DELETE FROM source_files;

-- name: CoverageIdentities :many
SELECT DISTINCT model_identity FROM usage_events
WHERE (sqlc.narg(model_after) IS NULL OR model_identity > sqlc.narg(model_after))
ORDER BY model_identity
LIMIT 256;

-- name: ScanCoverageEvents :many
SELECT id, app, ts_seconds, ts_nanos, model_raw, input_tokens, output_tokens,
  cache_write_tokens, cache_read_tokens, cache_write_5m, cache_write_1h
FROM usage_events
WHERE (app = coalesce(sqlc.narg(app_filter), app))
  AND (app = 'claude-code' OR origin_rank >= 1)
  AND (ts_seconds, ts_nanos, id) > (sqlc.arg(after_second), sqlc.arg(after_nanos), sqlc.arg(after_id))
  AND model_identity = sqlc.arg(model_identity)
  AND ts_seconds < sqlc.arg(end_second)
ORDER BY ts_seconds, ts_nanos, id
LIMIT 256;
