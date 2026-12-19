package history

import (
	"context"
	"database/sql"
	"encoding/hex"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
)

// v7 kept verified source keys and directory bases, but not workspace rows.
// Rebuild only keys that round-trip through the native identity encoder.
// v8 installations may already have replayed a subset of the original data.
func restoreMiMoWorkspaces(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT o.request_key,o.source_key,o.directory_scope,o.cwd_message_id,
 e.session_id,e.record_id,e.ts_seconds*1000 + e.ts_nanos/1000000,e.source_updated_ms,e.cwd_evidence
 FROM mimo_observations o CROSS JOIN usage_events e ON e.event_key=o.source_key
 WHERE e.app='mimo' AND o.state<>'import' AND e.session_id IS NOT NULL AND e.record_id IS NOT NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var request, source, scope, basis, session, id, evidence string
		var created, updated int64
		if err := rows.Scan(&request, &source, &scope, &basis, &session, &id, &created, &updated, &evidence); err != nil {
			return err
		}
		if request != model.IdentityPair(session, id) {
			continue
		}
		raw, ok := strings.CutPrefix(source, "native|mimo|")
		if !ok {
			continue
		}
		identity, ok := strings.CutSuffix(raw, "|"+request)
		if !ok {
			if !strings.HasPrefix(raw, "v2:") {
				continue
			}
			first, _, _ := strings.Cut(raw[3:], ":")
			decoded, err := hex.DecodeString(first)
			if err != nil {
				continue
			}
			identity = string(decoded)
		}
		ref := model.UsageEvent{Agent: model.MiMo, MiMoSource: identity, SessionID: session, RecordID: id}
		if identity == "" || strings.HasPrefix(identity, "path:") || ref.NativeSourceKey() != source {
			continue
		}
		// A previous observation belongs to this actor. Never infer the actor
		// from a directory inherited from a different stream.
		if scope == "" && evidence == "previous" && basis != "" {
			ref.RecordID = basis
			err = tx.QueryRowContext(ctx, `SELECT directory_scope FROM mimo_observations
 WHERE request_key=? AND source_key=?`, model.IdentityPair(session, basis), ref.NativeSourceKey()).Scan(&scope)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO mimo_workspaces
 (source_key,request_key,source_id,session_id,record_id,actor_scope,created_ms,updated_ms,zero_base,zero_cwd)
 VALUES(?,?,?,?,?,?,?,?,'','') ON CONFLICT(source_key) DO NOTHING`,
			source, request, identity, session, id, scope, created, updated); err != nil {
			return err
		}
	}
	return rows.Err()
}
