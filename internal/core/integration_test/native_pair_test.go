package integration_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func nativePairLine(app model.AgentKind, session, id string, input int) string {
	switch app {
	case model.Codex:
		return portCodexFixture(session, id, "2026-07-17T15:02:00Z", "C:/demo", 100, 5, 10, 20)
	case model.ClaudeCode:
		return strings.Replace(portClaudeLine(id, input, "C:/demo"), `"sessionId":"s"`, `"sessionId":"`+session+`"`, 1)
	default:
		return fmt.Sprintf(`{"type":"function_call","sessionId":%q,"timestamp":1791900000123,"providerData":{"messageId":%q,"model":"hy3","rawUsage":{"prompt_tokens":%d,"completion_tokens":1}}}`+"\n", session, id, input)
	}
}

func TestNativePairSamePositionUnitSeparator(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for _, app := range []model.AgentKind{model.Codex, model.ClaudeCode, model.WorkBuddy, model.WorkBuddyAI} {
		t.Run(app.String(), func(t *testing.T) {
			dir := filepath.Join(root, app.String())
			logs := filepath.Join(dir, "logs")
			opts := portReportOptions(filepath.Join(dir, "owned"), []report.SourcePlan{{Agent: app, Root: logs}})
			path := filepath.Join(logs, "p", "rollout-pairs.jsonl")
			line := func(first, second string) string {
				// The fingerprint puts model before session, then record ID.
				if app == model.Codex {
					first, second = second, first
				}
				return strings.ReplaceAll(nativePairLine(app, first, second, 9), "SEP", `\u001f`)
			}
			a, b := line("aSEPb", "c"), line("a", "bSEPc")
			tokens, input := 10, 9
			if app == model.Codex {
				tokens, input = 105, 70
			}
			check := func(phase string, n int) {
				t.Helper()
				s := portService(t)
				r, err := s.Summary(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				s.Release(r.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				if int(r.Totals.Requests) != n || r.Totals.Tokens.Total().String() != fmt.Sprint(n*tokens) ||
					r.Totals.Tokens.Input.String() != fmt.Sprint(n*input) || len(r.Warnings) != 0 {
					t.Fatalf("%s: requests=%d tokens=%s input=%s warnings=%v", phase, r.Totals.Requests, r.Totals.Tokens.Total(), r.Totals.Tokens.Input, r.Warnings)
				}
			}
			portWrite(t, path, a)
			check("first", 1)
			portWrite(t, path, b+"{}\n")
			check("replaced", 2)
			check("reopen", 2)
			opts.Refresh = true
			check("forced", 2)
			portWrite(t, path, b+a)
			check("both", 2)
		})
	}
}

func TestNativePairBoundariesAndLegacyReplay(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for _, app := range []model.AgentKind{model.Codex, model.ClaudeCode, model.WorkBuddy, model.WorkBuddyAI} {
		t.Run(app.String(), func(t *testing.T) {
			dir := filepath.Join(root, app.String())
			logs := filepath.Join(dir, "logs")
			opts := portReportOptions(filepath.Join(dir, "owned"), []report.SourcePlan{{Agent: app, Root: logs}})
			line := func(session, id string, input int) string {
				return nativePairLine(app, session, id, input)
			}
			path := filepath.Join(logs, "p", "rollout-pairs.jsonl")
			portWrite(t, path, line("a|b", "c", 9)+line("a", "b|c", 19))
			want := "30"
			if app == model.Codex {
				want = "210"
			}
			for _, phase := range []string{"cold", "upgrade", "cached", "forced", "moved"} {
				if phase == "upgrade" {
					// Simulate the old ambiguous alias, including the losing origin
					// and the initial event key still pointing at a different pair.
					editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
						seedLegacyPair(t, db, app)
					})
				}
				if phase == "moved" {
					portWrite(t, filepath.Join(logs, "p", "rollout-copy.jsonl"), line("a", "b|c", 19)+line("a|b", "c", 9))
				}
				opts.Refresh = phase == "forced"
				s := portService(t)
				r, err := s.Summary(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				p, err := s.QueryEvents(t.Context(), r.QueryID, query.EventFilter{})
				s.Release(r.QueryID)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				if r.Totals.Requests != 2 || r.Totals.Tokens.Total().String() != want || len(p.Rows) != 2 ||
					p.Rows[0].SessionID == p.Rows[1].SessionID || len(r.Warnings) != 0 {
					t.Fatalf("%s: requests=%d tokens=%s warnings=%v rows=%+v", phase, r.Totals.Requests, r.Totals.Tokens.Total(), r.Warnings, p.Rows)
				}
			}
		})
	}
}

func seedLegacyPair(t *testing.T, db *sql.DB, app model.AgentKind) {
	t.Helper()
	const loser = "(SELECT id FROM usage_events WHERE session_id='a|b')"
	const keeper = "(SELECT id FROM usage_events WHERE session_id='a')"
	alias := "'a|b|c'"
	if app == model.Codex {
		alias += " || '|' || input_tokens || '|' || output_tokens || '|' || cache_write_tokens || '|' || cache_read_tokens"
	}
	origins := "UPDATE event_origins SET event_id=" + keeper + " WHERE event_id=" + loser + ";"
	if app == model.ClaudeCode {
		// Claude declined the second origin and kept only one message.
		origins = "DELETE FROM event_origins WHERE event_id=" + loser + ";"
	}
	sqlText := origins + "DELETE FROM event_aliases WHERE event_id=" + loser + ";" +
		"UPDATE event_aliases SET identity_value=(SELECT " + alias + " FROM usage_events WHERE id=" + keeper + ");" +
		"DELETE FROM usage_events WHERE id=" + loser + ";" +
		"DELETE FROM history_meta WHERE key LIKE 'native_winner_key:%';" +
		"UPDATE source_files SET context_revision=replace(replace(replace(context_revision,'claude-terminal-v4','claude-terminal-v2'),'codex-quota-v4','codex-quota-v2'),'workbuddy-model-v2','');"
	if app != model.ClaudeCode {
		sqlText += "UPDATE usage_events SET event_key=(SELECT origin_key FROM event_origins ORDER BY origin_key LIMIT 1);"
	}
	if _, err := db.ExecContext(t.Context(), sqlText); err != nil {
		t.Fatal(err)
	}
}
