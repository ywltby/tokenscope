package integration_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestWorkBuddyCachedUpgradeEvidence(t *testing.T) {
	for _, mode := range []string{"same-root", "reenabled", "empty", "disabled", "middle-disabled", "middle-empty", "middle-incomplete", "middle-cached"} {
		t.Run(mode, func(t *testing.T) {
			checkWorkBuddyCachedUpgrade(t, mode)
		})
	}
}

func checkWorkBuddyCachedUpgrade(t *testing.T, mode string) {
	reenabled := mode != "same-root"
	middle := strings.HasPrefix(mode, "middle-")
	root := testutil.RecycledTempDir(t)
	for _, app := range []model.AgentKind{model.WorkBuddy, model.WorkBuddyAI} {
		t.Run(app.String(), func(t *testing.T) {
			dir := filepath.Join(root, app.String())
			logs := filepath.Join(dir, "logs")
			plans := []report.SourcePlan{{Agent: app, Root: logs}}
			if reenabled {
				plans = append(plans, report.SourcePlan{Agent: app, Root: filepath.Join(dir, "logs2")})
			}
			if mode == "disabled" || middle {
				plans = append(plans, report.SourcePlan{Agent: app, Root: filepath.Join(dir, "terminal")})
			}
			opts := portReportOptions(filepath.Join(dir, "owned"), plans)
			first := filepath.Join(logs, "p", "session.jsonl")
			second := filepath.Join(plans[len(plans)-1].Root, "p", "after.jsonl")
			var mid string
			if middle {
				mid = filepath.Join(plans[1].Root, "p", "middle.jsonl")
			}
			line := func(raw, record string, input int, stamp string) string {
				body := strings.Replace(nativePairLine(app, "s", record, input), "hy3", raw, 1)
				return strings.Replace(strings.ReplaceAll(body, "SEP", `\u001f`), "1791900000123", stamp, 1)
			}
			earlyA := line("mSEPs", "r", 9, "1791900000123")
			earlyB := line("m", "sSEPr", 9, "1791900000123")
			finalA := line("new", "r", 19, "1791900000125")
			finalB := line("m", "sSEPr", 29, "1791900000124")
			check := func(wantRequests uint64, wantTokens string, warn bool) {
				t.Helper()
				service := portService(t)
				result, err := service.Summary(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				service.Release(result.QueryID)
				if err := service.Close(); err != nil {
					t.Fatal(err)
				}
				if result.Totals.Requests != wantRequests || result.Totals.Tokens.Total().String() != wantTokens || (len(result.Warnings) > 0) != warn {
					t.Fatalf("requests=%d tokens=%s warnings=%v", result.Totals.Requests, result.Totals.Tokens.Total(), result.Warnings)
				}
			}
			portWrite(t, first, earlyB+finalB)
			portWrite(t, second, finalA)
			if mode == "disabled" || middle {
				portWrite(t, filepath.Join(plans[1].Root, "p", "before.jsonl"), "{}\n")
			}
			if mode == "middle-cached" {
				portWrite(t, mid, finalA)
			}
			check(2, "50", false)
			editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
				anchor := model.UsageEvent{Agent: app, TS: time.UnixMilli(1791900000123).UTC(), Model: "m", SessionID: "s",
					RecordID: "s\x1fr", InputTokens: 9, OutputTokens: 1, SourcePath: first}
				if _, err := db.Exec(`UPDATE event_aliases SET event_id=(SELECT id FROM usage_events WHERE record_id<>'r');
					DELETE FROM event_origins WHERE event_id=(SELECT id FROM usage_events WHERE record_id='r');
					DELETE FROM usage_events WHERE record_id='r';
					UPDATE source_files SET context_revision='7|workbuddy-model-v6'`); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec("UPDATE usage_events SET event_key=?", anchor.LegacyNativeSourceKey()); err != nil {
					t.Fatal(err)
				}
				if mode == "middle-cached" {
					// v7 could checkpoint an ordinary loser while both its
					// earlier evidence and its terminal were still pending.
					if _, err := db.Exec("UPDATE source_files SET context_revision='7|workbuddy-model-v7' WHERE path=?", strings.ToLower(mid)); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := db.Exec(`INSERT INTO event_origins(event_id,app,origin_kind,origin_key,parser_revision)
					SELECT event_id,app,origin_kind,?,parser_revision FROM event_origins LIMIT 1`, anchor.LegacyNativeSourceKey()); err != nil {
					t.Fatal(err)
				}
			})
			if reenabled {
				opts.SourcePlans = plans[:1]
				check(1, "30", false)
				opts.SourcePlans = plans[1:]
				portWrite(t, filepath.Join(plans[1].Root, "p", "before.jsonl"), earlyA)
				if middle {
					if mode != "middle-cached" {
						portWrite(t, mid, finalA)
					}
					portWrite(t, second, line("last", "r", 39, "1791900000126"))
				}
			}
			check(1, "30", true)
			check(1, "30", true)
			if reenabled {
				opts.SourcePlans = plans
			} else {
				portWrite(t, second, earlyA+finalA)
			}
			want := "50"
			switch mode {
			case "empty":
				portWrite(t, second, "{}\n")
				want = "40"
			case "disabled":
				opts.SourcePlans = plans[:2]
				want = "40"
			case "middle-disabled":
				opts.SourcePlans = plans[:2]
			case "middle-empty", "middle-cached":
				portWrite(t, second, "")
			case "middle-incomplete":
				portWrite(t, second, "{\"status\":\"incomplete\"}\n")
			}
			check(2, want, false)
			check(2, want, false)
			opts.Refresh = true
			check(2, want, false)
		})
	}
}

func TestWorkBuddyContinuousUpgrade(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for _, app := range []model.AgentKind{model.WorkBuddy, model.WorkBuddyAI} {
		for _, mode := range []string{"trim", "append", "model", "already-split", "already-updated", "both", "both-upgraded", "both-model", "both-reverse", "both-moved"} {
			t.Run(app.String()+"/"+mode, func(t *testing.T) {
				dir := filepath.Join(root, app.String(), mode)
				logs := filepath.Join(dir, "logs")
				opts := portReportOptions(filepath.Join(dir, "owned"), []report.SourcePlan{{Agent: app, Root: logs}})
				path := filepath.Join(logs, "p", "session.jsonl")
				line := func(raw, record string, n int) string {
					body := strings.Replace(nativePairLine(app, "s", record, n), "hy3", raw, 1)
					return strings.ReplaceAll(body, "SEP", `\u001f`)
				}
				a, b := line("m", "sSEPr", 9), line("mSEPs", "r", 9)
				check := func(body, want string) {
					t.Helper()
					portWrite(t, path, body)
					s := portService(t)
					r, err := s.Summary(t.Context(), opts)
					if err != nil {
						t.Fatal(err)
					}
					s.Release(r.QueryID)
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					if r.Totals.Requests != 2 || r.Totals.Tokens.Total().String() != want || len(r.Warnings) != 0 {
						t.Fatalf("requests=%d tokens=%s warnings=%v", r.Totals.Requests, r.Totals.Tokens.Total(), r.Warnings)
					}
				}
				check(b+a, "20")
				updatedA, updatedB := "m", "mSEPs"
				if mode == "both-model" {
					updatedA, updatedB = "m-a", "m-b"
				}
				nextA := strings.Replace(line(updatedA, "sSEPr", 19), "1791900000123", "1791900000124", 1)
				nextB := strings.Replace(line(updatedB, "r", 29), "1791900000123", "1791900000125", 1)
				if mode == "both-upgraded" || mode == "both-moved" {
					check(b+a+nextA, "30")
				}
				advanced := b + a + strings.Replace(line("m2", "r", 19), "1791900000123", "1791900000124", 1)
				if mode == "already-updated" {
					check(advanced, "30")
				}
				if mode == "already-split" {
					check(b+a+b, "20")
				}
				var first string
				editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
					if err := db.QueryRow("SELECT event_key FROM usage_events WHERE record_id='r'").Scan(&first); err != nil {
						t.Fatal(err)
					}
					e := model.UsageEvent{Agent: app, TS: time.UnixMilli(1791900000123).UTC(), Model: "m", SessionID: "s",
						RecordID: "s\x1fr", InputTokens: 9, OutputTokens: 1, SourcePath: path, Line: 0}
					legacy := e.LegacyNativeSourceKey()
					if mode == "already-updated" {
						const keepB = "(SELECT id FROM usage_events WHERE record_id='r')"
						if _, err := db.Exec("UPDATE event_origins SET event_id=" + keepB + "; UPDATE event_aliases SET event_id=" + keepB + "; DELETE FROM usage_events WHERE record_id<>'r'"); err != nil {
							t.Fatal(err)
						}
						if _, err := db.Exec("UPDATE usage_events SET event_key=?", legacy); err != nil {
							t.Fatal(err)
						}
						if _, err := db.Exec("INSERT INTO event_origins(event_id,app,origin_kind,origin_key,parser_revision) SELECT event_id,app,origin_kind,?,parser_revision FROM event_origins LIMIT 1", legacy); err != nil {
							t.Fatal(err)
						}
						return
					}
					// 291e793 attached both framed positions to A. A partial
					// split by 096b3a0 left the first B position there too.
					const owner = "(SELECT id FROM usage_events WHERE record_id<>'r')"
					for _, stmt := range []string{
						"UPDATE event_origins SET event_id=" + owner + " WHERE origin_key=?",
						"UPDATE usage_events SET event_key=? WHERE id=" + owner,
						"INSERT INTO event_origins(event_id,app,origin_kind,origin_key,parser_revision) SELECT event_id,app,origin_kind,?,parser_revision FROM event_origins LIMIT 1",
					} {
						arg := legacy
						if strings.HasPrefix(stmt, "UPDATE event_origins") {
							arg = first
						}
						if _, err := db.Exec(stmt, arg); err != nil {
							t.Fatal(err)
						}
					}
					if mode == "already-split" {
						if _, err := db.Exec("UPDATE usage_events SET event_key=(SELECT origin_key FROM event_origins WHERE event_id=usage_events.id LIMIT 1) WHERE record_id='r'"); err != nil {
							t.Fatal(err)
						}
					} else if _, err := db.Exec("UPDATE event_aliases SET event_id=" + owner + "; DELETE FROM usage_events WHERE record_id='r'"); err != nil {
						t.Fatal(err)
					}
				})
				opts.Refresh = true
				switch mode {
				case "both", "both-upgraded", "both-model", "both-reverse", "both-moved":
					if mode == "both-moved" {
						b = "{}\n" + b
					}
					if mode == "both-reverse" {
						nextA, nextB = nextB, nextA
					}
					check(b+a+nextA+nextB, "50")
					check(b+a+nextA+nextB, "50")
				case "already-updated":
					check(advanced, "30")
					check(advanced, "30")
				case "trim", "already-split":
					if mode == "trim" {
						check(b+a+b, "20")
					}
					check(b+a, "20")
					check(b+a, "20")
				default:
					raw := "mSEPs"
					if mode == "model" {
						raw = "m2"
					}
					body := b + a + strings.Replace(line(raw, "r", 19), "1791900000123", "1791900000124", 1)
					check(body, "30")
					check(body, "30")
				}
				editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
					var record string
					if err := db.QueryRow("SELECT record_id FROM usage_events JOIN event_origins ON event_id=usage_events.id WHERE origin_key=?", first).Scan(&record); err != nil || record != "r" {
						t.Fatalf("first B position belongs to %q: %v", record, err)
					}
				})
			})
		}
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
		"UPDATE source_files SET context_revision=replace(replace(replace(context_revision,'claude-settings-v6','claude-terminal-v2'),'codex-settings-v5','codex-quota-v2'),'workbuddy-model-v8','workbuddy-model-v6');"
	if app != model.ClaudeCode {
		sqlText += "UPDATE usage_events SET event_key=(SELECT origin_key FROM event_origins ORDER BY origin_key LIMIT 1);"
	}
	if _, err := db.ExecContext(t.Context(), sqlText); err != nil {
		t.Fatal(err)
	}
}
