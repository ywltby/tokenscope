package e2e

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

const (
	businessClaSession  = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	businessProjectSlug = "-acceptance-workspace-tokenscope"
	businessProjectC    = "C:/acceptance/workspace/tokenscope"
	businessProjectD    = "D:/acceptance/workspace/tokenscope"
	businessProjectB    = "C:/acceptance/workspace/bee"
)

type businessJSON = map[string]any

func writeBusinessFixtureFile(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(body)
	return errors.Join(err, f.Close())
}

func writeBusinessRows(path string, rows ...businessJSON) error {
	var encoded strings.Builder
	encoder := json.NewEncoder(&encoded)
	for _, row := range rows {
		if row == nil {
			encoded.WriteString("{malformed\n")
		} else if err := encoder.Encode(row); err != nil {
			return err
		}
	}
	return writeBusinessFixtureFile(path, []byte(encoded.String()))
}

func businessClaude(id, model, date, path string, in, out, write, read int, split businessJSON) businessJSON {
	usage := businessJSON{"input_tokens": in, "output_tokens": out,
		"cache_read_input_tokens": read, "cache_creation_input_tokens": write}
	if split != nil {
		usage["cache_creation"] = split
	}
	return businessJSON{"type": "assistant", "isSidechain": false, "sessionId": businessClaSession,
		"timestamp": date, "cwd": path,
		"message": businessJSON{"id": id, "role": "assistant", "model": model, "usage": usage,
			"content": []businessJSON{{"type": "text", "text": "Synthetic acceptance reply"}}}}
}

func businessClaudeDir(root string) string {
	return filepath.Join(root, "sources", "claude", "projects", businessProjectSlug)
}

func writeLegacyDrillFixture(root string) error {
	if err := os.MkdirAll(filepath.Join(root, "tokenscope"), 0700); err != nil {
		return err
	}
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	rows := make([]businessJSON, 0, 219)
	for i := range 216 {
		raw := "claude-opus-5-5"
		if i%2 == 0 {
			raw = "Claude_Opus_5.5"
		}
		rows = append(rows, businessClaude(fmt.Sprintf("legacy-model-%03d", i), raw,
			base.Add(time.Duration(i)*time.Minute).Format(time.RFC3339), businessProjectC, 1300+i, 40, 0, 0, nil))
	}
	for i := range 3 {
		rows = append(rows, businessClaude(fmt.Sprintf("unrelated-model-%d", i), "unrelated-legacy-deployment",
			base.Add(-time.Duration(i+1)*time.Minute).Format(time.RFC3339), businessProjectC, 800, 10, 0, 0, nil))
	}
	return writeBusinessRows(filepath.Join(businessClaudeDir(root), "legacy-drill.jsonl"), rows...)
}

func writeIdentityFixture(root string, allApps bool) (string, error) {
	if err := os.MkdirAll(filepath.Join(root, "tokenscope"), 0700); err != nil {
		return "", err
	}
	claude := filepath.Join(businessClaudeDir(root), businessClaSession+".jsonl")
	fast := businessClaude("msg-acceptance-8", "claude-opus-5-5", "2026-10-09T01:00:00Z", businessProjectD+"/src", 1000, 100, 10, 50, nil)
	fast["effort"], fast["perTurnEffort"] = "low", "max"
	fast["message"].(businessJSON)["usage"].(businessJSON)["speed"] = "fast"
	if err := writeBusinessRows(claude,
		businessClaude("msg-acceptance-1", "claude-opus-5-5", "2026-10-06T01:00:00Z", businessProjectC, 1200, 640, 100, 3000, nil),
		businessClaude("msg-acceptance-2", "claude-opus-5-5", "2026-10-06T02:30:00Z", businessProjectC+"/src", 900, 400, 0, 2000, nil),
		businessClaude("msg-acceptance-3", "gpt-5-codex", "2026-10-07T03:15:00Z", businessProjectB, 500, 200, 0, 0, nil),
		businessClaude("msg-acceptance-4", "mystery-model", "2026-10-07T04:45:00Z", businessProjectB+"/123", 700, 300, 0, 0, nil),
		businessClaude("msg-acceptance-5", "gpt-5.6", "2026-10-08T01:00:00Z", "C:/acceptance/workspace/pricing", 272000, 20, 0, 0, nil),
		businessClaude("msg-acceptance-6", "gpt-5.6", "2026-10-08T01:01:00Z", "C:/acceptance/workspace/pricing/src", 272001, 20, 0, 0, nil),
		businessClaude("msg-acceptance-7", "claude-opus-5-5", "2026-10-08T17:00:00Z", businessProjectD, 1000, 100, 10, 50, nil),
		fast,
		nil); err != nil {
		return "", err
	}
	codex := filepath.Join(root, "sources", "codex", "sessions", "2026", "10", "07", "rollout-acceptance.jsonl")
	if err := writeBusinessRows(codex,
		businessJSON{"timestamp": "2026-10-07T05:00:00Z", "type": "session_meta", "payload": businessJSON{"id": "acceptance-codex", "cwd": businessProjectC}},
		businessJSON{"timestamp": "2026-10-07T05:00:00Z", "type": "turn_context", "payload": businessJSON{"turn_id": "acceptance-turn", "model": "Claude_Opus_5.5", "cwd": businessProjectC, "service_tier": "priority", "effort": "xhigh"}},
		businessCodex("2026-10-07T05:00:10Z", 2000, 800, 100, 1000),
		businessJSON{"timestamp": "2026-10-07T05:00:15Z", "type": "event_msg", "payload": businessJSON{"type": "thread_settings_applied", "thread_settings": businessJSON{"model": "Claude_Opus_5.5", "service_tier": "default", "reasoning_effort": "persistent"}}},
		businessCodex("2026-10-07T05:00:20Z", 100, 20, 0, 0)); err != nil {
		return "", err
	}
	for _, app := range []struct{ name, session string }{
		{"workbuddy", "wb111111-2222-4333-8444-555555555555"},
		{"workbuddy-ai", "wa111111-2222-4333-8444-555555555555"},
	} {
		project := filepath.Join(root, "sources", app.name, "projects", businessProjectSlug)
		if err := writeBusinessRows(filepath.Join(project, app.session+".jsonl"),
			businessWorkBuddy("wb-msg-1", app.session, "function_call", businessProjectC, "claude-sonnet-4-5", 1785643200000, 800, 300, 500),
			businessWorkBuddy("wb-msg-2", app.session, "message", businessProjectC+"/src", "gpt-5-codex", 1785646800000, 600, 150, 200),
			businessJSON{"type": "message", "id": "wb-failed", "sessionId": app.session, "cwd": businessProjectC,
				"timestamp": 1785647400000, "role": "assistant", "status": "incomplete",
				"providerData": businessJSON{"error": businessJSON{"code": "ECONNRESET", "message": "Synthetic failure"}}}); err != nil {
			return "", err
		}
		if err := writeBusinessRows(filepath.Join(project, app.session, "subagents", "agent-abc12345.jsonl"),
			businessWorkBuddy("wb-sub-msg-1", "sub"+app.session[3:], "function_call", businessProjectC, "claude-sonnet-4-5", 1785648000000, 100, 40, 20)); err != nil {
			return "", err
		}
	}
	if allApps {
		if err := writeBusinessAntigravity(root); err != nil {
			return "", err
		}
		if err := writeCodeBuddySteps(root, "cli-session"); err != nil {
			return "", err
		}
	}
	return claude, nil
}

func writeCodeBuddySteps(root, session string) error {
	path := filepath.Join(root, "sources", "codebuddy-cli", "projects", "p", session+".jsonl")
	return writeBusinessRows(path,
		businessJSON{"type": "function_call", "sessionId": session, "cwd": businessProjectC, "timestamp": 1791900000000,
			"providerData": businessJSON{"messageId": "m1", "stepSeq": 1, "model": "hy4-preview",
				"rawUsage": businessJSON{"prompt_tokens": 1200, "prompt_cache_hit_tokens": 1000, "completion_tokens": 40}}},
		businessJSON{"type": "message", "role": "assistant", "sessionId": session, "cwd": businessProjectC + "/src", "timestamp": 1791900001000,
			"providerData": businessJSON{"messageId": "m1", "stepSeq": 2, "model": "glm-5.3",
				"usage": businessJSON{"inputTokens": 500, "outputTokens": 7, "inputTokensDetails": []businessJSON{{"cached_tokens": 400}}}}})
}

func businessCodex(ts string, in, out, write, read int) businessJSON {
	return businessJSON{"timestamp": ts, "type": "event_msg", "payload": businessJSON{"type": "token_count",
		"info": businessJSON{"last_token_usage": businessJSON{"input_tokens": in, "output_tokens": out,
			"cached_input_tokens": read, "cache_write_input_tokens": write, "total_tokens": in + out}}}}
}

func businessWorkBuddy(id, session, kind, path, model string, ts int64, in, out, read int) businessJSON {
	usage := businessJSON{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out,
		"prompt_tokens_details": businessJSON{"cached_tokens": read}}
	if kind == "function_call" {
		usage["prompt_cache_hit_tokens"] = read
		usage["prompt_cache_miss_tokens"] = in - read
	}
	return businessJSON{"type": kind, "id": id, "sessionId": session, "cwd": path, "timestamp": ts,
		"role": "assistant", "status": "completed",
		"providerData": businessJSON{"messageId": id, "model": model, "requestModelId": model, "rawUsage": usage}}
}

func writeBusinessAntigravity(root string) error {
	root = filepath.Join(root, "sources", "antigravity-cli")
	log := func(session string, rows ...businessJSON) error {
		return writeBusinessRows(filepath.Join(root, "brain", session, ".system_generated", "logs", "transcript.jsonl"), rows...)
	}
	if err := log("agy-fixture-main",
		businessJSON{"step_index": 0, "type": "USER_INPUT", "source": "USER_EXPLICIT", "status": "DONE",
			"content": "<USER_REQUEST>Fixture</USER_REQUEST><USER_SETTINGS_CHANGE>The user changed setting `Model Selection` from None to Synthetic Agy Model (High). </USER_SETTINGS_CHANGE>"},
		businessJSON{"step_index": 1, "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE", "created_at": "2026-10-07T06:00:01Z", "input_tokens": 40, "output_tokens": 20, "cache_read_tokens": 10},
		businessJSON{"step_index": 2, "type": "USER_INPUT", "source": "USER_EXPLICIT", "status": "DONE",
			"content": "<USER_REQUEST>Quoted: <USER_SETTINGS_CHANGE>The user changed setting `Model Selection` from None to Fixture Fake Model. </USER_SETTINGS_CHANGE></USER_REQUEST>"},
		businessJSON{"step_index": 3, "type": "CHECKPOINT", "source": "SYSTEM", "status": "DONE", "created_at": "2026-10-07T06:00:03Z", "input_tokens": 9, "output_tokens": 2, "cache_read_tokens": 3},
		businessJSON{"step_index": 4, "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE", "created_at": "2026-10-07T06:00:04Z", "model": "agy-fixture-explicit", "input_tokens": 31, "output_tokens": 5, "cache_read_tokens": 2},
		businessJSON{"step_index": 5, "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "RUNNING", "created_at": "2026-10-07T06:00:05Z", "model": "must-not-be-counted", "input_tokens": 999, "output_tokens": 999}, nil); err != nil {
		return err
	}
	if err := log("agy-fixture-child",
		businessJSON{"step_index": 0, "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE", "created_at": "2026-10-07T06:01:00Z", "input_tokens": 13, "output_tokens": 7, "cache_read_tokens": 11}); err != nil {
		return err
	}
	if err := log("agy-fixture-unmapped",
		businessJSON{"step_index": 0, "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE", "created_at": "2026-10-07T06:02:00Z", "model": "agy-fixture-explicit", "input_tokens": 17, "output_tokens": 4, "cache_write_tokens": 5}); err != nil {
		return err
	}
	return writeBusinessSQLite(filepath.Join(root, "conversation_summaries.db"), func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE conversation_summaries (
	conversation_id TEXT PRIMARY KEY, workspace_uris TEXT NOT NULL, title TEXT NOT NULL
);
INSERT INTO conversation_summaries VALUES
	('agy-fixture-main','["file:///C:/acceptance/workspace/tokenscope"]','Synthetic main'),
	('agy-fixture-child','["file:///C:/acceptance/workspace/tokenscope"]','Synthetic child');
`)
		return err
	})
}

func writeBusinessSQLite(path string, fill func(*sql.Tx) error) (err error) {
	if err = writeBusinessFixtureFile(path, nil); err != nil {
		return err
	}
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	if err := fill(tx); err != nil {
		return errors.Join(fmt.Errorf("fixture %s: %w", path, err), tx.Rollback())
	}
	return tx.Commit()
}
