-- name: GetMeta :one
SELECT value FROM history_meta WHERE key = ?;

-- name: UpsertMeta :exec
INSERT INTO history_meta (key, value) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value;

-- name: ListMetaAfter :many
SELECT key, value FROM history_meta
WHERE key > sqlc.arg(after_key)
ORDER BY key
LIMIT sqlc.arg(batch_size);
