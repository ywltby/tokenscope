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
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func editPositionFixture(t *testing.T, dir string, edit func(*sql.DB)) {
	t.Helper()
	db, err := sqliteengine.OpenReadWrite(filepath.Join(dir, "history.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	edit(db)
}

func TestWorkBuddyReparseRejectedModelCheckpoint(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for _, app := range []model.AgentKind{model.WorkBuddy, model.WorkBuddyAI} {
		t.Run(app.String(), func(t *testing.T) {
			dir := filepath.Join(root, app.String())
			logs := filepath.Join(dir, "logs")
			o := portReportOptions(filepath.Join(dir, "owned"), []report.SourcePlan{{Agent: app, Root: logs}})
			line := `{"type":"function_call","sessionId":"s","timestamp":1791900000123,"providerData":{"messageId":"r","model":"-","requestModelId":"hy3","rawUsage":{"prompt_tokens":1100,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":100}}}}` + "\n"
			path := filepath.Join(logs, "project", "s.jsonl")
			portWrite(t, path, line)
			for _, phase := range []string{"cold", "upgrade", "cached", "append", "forced"} {
				if phase == "upgrade" {
					// The old parser discarded the event but registered the unchanged file.
					editPositionFixture(t, o.DataDir, func(db *sql.DB) {
						if _, err := db.ExecContext(t.Context(), `DELETE FROM event_origins; DELETE FROM event_aliases; DELETE FROM usage_events; UPDATE source_files SET context_revision='7|'`); err != nil {
							t.Fatal(err)
						}
					})
				}
				if phase == "append" {
					portWrite(t, path, line+strings.NewReplacer("hy3", "._-", "0123", "0124").Replace(line))
				}
				o.Refresh = phase == "forced"
				s := portService(t)
				q, err := s.Summary(t.Context(), o)
				if err != nil {
					t.Fatal(err)
				}
				p, err := s.QueryEvents(t.Context(), q.QueryID, query.EventFilter{})
				s.Release(q.QueryID)
				if closeErr := s.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if err != nil || len(p.Rows) != 1 || p.Rows[0].Model != "hy3" || q.Totals.Requests != 1 || q.Totals.Tokens.Total().String() != "1300" || len(q.Warnings) != 0 {
					t.Errorf("%s: %d requests / %s tokens / %v / %v", phase, q.Totals.Requests, q.Totals.Tokens.Total(), q.Warnings, err)
				}
			}
		})
	}
}

// All observations have one identity, the same timestamp and ten tokens.
// The winning project, price and filter must always reflect the same row.
func TestNativePositionMissingProofRetriesOnlyAffectedFile(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	logs := filepath.Join(root, "logs")
	opts := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: model.WorkBuddy, Root: logs}})
	line := func(project string, in int) string {
		return fmt.Sprintf(`{"type":"function_call","sessionId":"s","cwd":"C:/%s","timestamp":1791900000123,"providerData":{"messageId":"id","model":"sample","rawUsage":{"prompt_tokens":%d,"completion_tokens":%d}}}`+"\n", project, in, 10-in)
	}
	portWrite(t, filepath.Join(logs, "p", "a.jsonl"), line("a", 2))
	for _, phase := range []string{"seed", "missing", "retry", "recovered"} {
		if phase == "missing" || phase == "recovered" {
			editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
				stmt := `INSERT INTO history_meta(key,value) SELECT 'native_winner_key:'||id,'unowned' FROM usage_events`
				if phase == "recovered" {
					stmt = `DELETE FROM history_meta WHERE key LIKE 'native_winner_key:%'`
				}
				if _, err := db.ExecContext(t.Context(), stmt); err != nil {
					t.Fatal(err)
				}
			})
		}
		if phase == "missing" {
			portWrite(t, filepath.Join(logs, "p", "z.jsonl"), line("z", 7))
		}
		s := portService(t)
		r, err := s.Summary(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		s.Release(r.QueryID)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		input := "2"
		if phase == "recovered" {
			input = "7"
		}
		warn := phase == "missing" || phase == "retry"
		if r.Totals.Requests != 1 || r.Totals.Tokens.Input.String() != input || strings.Contains(fmt.Sprint(r.Warnings), "胜出来源") != warn {
			t.Fatalf("%s: requests %d input %s warnings %v", phase, r.Totals.Requests, r.Totals.Tokens.Input, r.Warnings)
		}
		editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
			var pending int
			if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_files WHERE fingerprint=''`).Scan(&pending); err != nil || (pending == 1) != warn || pending > 1 {
				t.Fatalf("%s pending files=%d: %v", phase, pending, err)
			}
		})
	}
}

func TestNativePositionAcrossScans(t *testing.T) {
	parent := testutil.RecycledTempDir(t)
	at := time.Date(2026, 7, 17, 15, 2, 0, 0, time.UTC)
	for _, tc := range []struct {
		app     model.AgentKind
		variant string
	}{
		{model.WorkBuddy, "workbuddy"}, {model.WorkBuddyAI, "workbuddy-ai"},
		{model.Codex, "strong"}, {model.Codex, "weak"},
	} {
		block := func(where string, input int) (string, string) {
			if tc.app != model.Codex {
				return "", fmt.Sprintf(`{"type":"function_call","sessionId":"s","cwd":"C:/%s","timestamp":%d,"providerData":{"messageId":"id","model":"sample","rawUsage":{"prompt_tokens":%d,"completion_tokens":%d}}}`+"\n", where, at.UnixMilli(), input, 10-input)
			}
			if tc.variant == "weak" {
				input = 7
			}
			u := codexPortUsage{input: uint64(input), output: uint64(10 - input), total: 10}
			start := codexPortStart(at, "s", "sample")
			for _, l := range start {
				l["payload"].(map[string]any)["cwd"] = "C:/" + where
			}
			last := codexPortRecord(at, "s", "turn", "r|1", u)
			if tc.variant == "weak" {
				last = codexPortCount(at, u, u)
			}
			return string(codexPortJSONL(t, start)), string(codexPortJSONL(t, []codexPortLine{last}))
		}
		for _, mode := range []string{"azm", "amz", "same-content", "legacy", "line"} {
			if tc.variant == "weak" && mode == "line" {
				continue
			}
			t.Run(tc.variant+"/"+mode, func(t *testing.T) {
				dir := filepath.Join(parent, tc.variant, mode)
				logs := filepath.Join(dir, "logs")
				opts := portReportOptions(filepath.Join(dir, "owned"), []report.SourcePlan{{Agent: tc.app, Root: logs}})
				price := func() {
					portWrite(t, filepath.Join(opts.DataDir, "pricing.toml"), "[[model]]\nprefix='sample'\ninput=1\noutput=2\n")
				}
				price()
				s := portService(t)
				closeService := func() {
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
				}
				check := func(phase string, final bool) {
					t.Helper()
					r, err := s.Summary(t.Context(), opts)
					if err != nil {
						t.Fatal(err)
					}
					defer s.Release(r.QueryID)
					if r.Totals.Requests != 1 || len(r.Warnings) != 0 {
						t.Fatalf("%s: requests %d, %v", phase, r.Totals.Requests, r.Warnings)
					}
					if !final {
						return
					}
					project := "C:/z"
					p, err := s.QueryEvents(t.Context(), r.QueryID, query.EventFilter{Project: &project})
					if err != nil || len(p.Rows) != 1 || p.Rows[0].Project != project || p.Rows[0].Input.String() != "7" || p.Rows[0].Output.String() != "3" || r.Totals.CostUSD.String() != "0.000013" {
						t.Errorf("%s: project matches %d, %s input / %s output, %s USD / %v", phase, len(p.Rows), r.Totals.Tokens.Input, r.Totals.Tokens.Output, r.Totals.CostUSD, err)
					}
				}
				if mode == "line" {
					prefix, first := block("z", 2)
					_, last := block("z", 7)
					body := strings.Repeat("{}\n", 9-strings.Count(prefix, "\n")) + prefix + first
					path := filepath.Join(logs, "p", "rollout-s.jsonl")
					portWrite(t, path, body)
					check("line 9", false)
					portWrite(t, path, body+last)
					check("line 10", true)
				} else {
					order := "azm"
					if mode == "amz" {
						order = mode
					}
					for i, name := range strings.Split(order, "") {
						project, n := name, map[string]int{"a": 2, "m": 5, "z": 7}[name]
						if mode == "same-content" && name == "a" {
							project, n = "z", 7
						}
						prefix, last := block(project, n)
						portWrite(t, filepath.Join(logs, "p", "rollout-"+name+".jsonl"), prefix+last)
						check(name, i == 2)
					}
					if mode == "legacy" {
						closeService()
						editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
							// Simulate the old m payload under the durable a event key.
							in, out := "5", "5"
							if tc.variant == "weak" {
								in, out = "7", "3"
							}
							rev := "7|"
							if tc.app == model.Codex {
								rev += "codex-quota-v2"
							}
							if _, err := db.ExecContext(t.Context(), `UPDATE usage_events SET project_key='C:/m',session_initial_cwd='C:/m',event_cwd='C:/m',input_tokens=?,output_tokens=?`, in, out); err != nil {
								t.Fatal(err)
							}
							if _, err := db.ExecContext(t.Context(), `DELETE FROM history_meta WHERE key LIKE 'native_winner_key:%'`); err != nil {
								t.Fatal(err)
							}
							if _, err := db.ExecContext(t.Context(), `UPDATE source_files SET context_revision=?`, rev); err != nil {
								t.Fatal(err)
							}
						})
						s = portService(t)
					}
				}
				check("repeat", true)
				closeService()
				s = portService(t)
				check("reopen", true)
				opts.Refresh = true
				check("forced", true)
				closeService()
				s = portService(t)
				opts.DataDir, opts.Refresh = filepath.Join(dir, "cold"), false
				price()
				check("cold", true)
			})
		}
	}
}
