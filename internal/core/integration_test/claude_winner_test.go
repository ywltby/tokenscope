package integration_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/claude"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func claudeWinnerOptions(t *testing.T, root, data string) report.SummaryOptions {
	t.Helper()
	portWrite(t, filepath.Join(root, data, "pricing.toml"), "[[model]]\nprefix='claude-sonnet-4-5'\ninput=1\noutput=2\n")
	return portReportOptions(filepath.Join(root, data), []report.SourcePlan{{Agent: model.ClaudeCode, Root: filepath.Join(root, "logs")}})
}

func claudeWinnerLine(session, project string, in int, copy bool) string {
	line := strings.Replace(portClaudeLine("message", in, project), "\"output_tokens\":1", fmt.Sprintf("\"output_tokens\":%d", 10-in), 1)
	fields := fmt.Sprintf("\"sessionId\":%q", session)
	if copy {
		fields += ",\"requestId\":\"request\",\"uuid\":\"uuid\""
	}
	return strings.Replace(line, "\"sessionId\":\"s\"", fields, 1)
}

func checkClaudeWinner(t *testing.T, service *report.Service, opts report.SummaryOptions, phase, session, project string) string {
	t.Helper()
	ctx := t.Context()
	h, err := service.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Release(h.QueryID)
	got, err := service.QuerySummary(ctx, h.QueryID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.QueryEvents(ctx, h.QueryID, query.EventFilter{})
	if err != nil || page.Total != 1 || len(page.Rows) != 1 {
		t.Fatalf("%s: %+v / %v", phase, page, err)
	}
	row := page.Rows[0]
	t.Logf("%s %d requests, session=%s project=%s %s/%s cost=%s", phase, got.Totals.Requests, row.SessionID, row.Project, row.Input.String(), row.Output.String(), got.Totals.CostUSD.String())
	if got.Totals.Requests != 1 || got.Totals.Tokens.Total().String() != "10" || got.Totals.CostUSD.String() != "0.000013" ||
		row.SessionID != session || row.Project != project || row.SessionInitialCWD == nil || *row.SessionInitialCWD != project || row.EventCWD == nil || *row.EventCWD != project ||
		row.Input.String() != "7" || row.Output.String() != "3" || row.CostUSD == nil || row.CostUSD.String() != "0.000013" {
		t.Errorf("%s: want one %s %s 7/3 at 0.000013 USD, got %+v / %v", phase, session, project, row, got.Warnings)
	}
	filtered, err := service.QueryEvents(ctx, h.QueryID, query.EventFilter{Project: &project})
	if err != nil || filtered.Total != 1 || len(filtered.Rows) != 1 || filtered.Rows[0].RowID != row.RowID {
		t.Errorf("%s: project %q did not select exactly that request: %+v / %v", phase, project, filtered, err)
	}
	return row.RowID
}

func checkClaudeCycles(t *testing.T, root, order string, copied bool) {
	t.Helper()
	opts := claudeWinnerOptions(t, root, "owned")
	service := portService(t)
	session, project := "s", "C:/z"
	if copied {
		session, project = "a", "C:/a"
	}
	var initial string
	for i, name := range strings.Split(order, "") {
		s, in := "s", map[string]int{"a": 2, "z": 7, "m": 5}[name]
		if copied {
			s, in = name, 7
		}
		portWrite(t, filepath.Join(root, "logs", name+".jsonl"), claudeWinnerLine(s, "C:/"+name, in, copied))
		if i == len(order)-1 {
			break
		}
		summary, err := service.Summary(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		page, err := service.QueryEvents(t.Context(), summary.QueryID, query.EventFilter{})
		service.Release(summary.QueryID)
		if err != nil || len(page.Rows) != 1 {
			t.Fatalf("%s before %d: %+v / %v", order, i, page, err)
		}
		initial = page.Rows[0].RowID
	}
	for _, phase := range []string{"incremental", "repeat", "restart", "forced", "cold"} {
		if phase == "restart" || phase == "cold" {
			if err := service.Close(); err != nil {
				t.Fatal(err)
			}
			service = portService(t)
		}
		if phase == "cold" {
			opts = claudeWinnerOptions(t, root, "cold")
		}
		opts.Refresh = phase == "forced"
		if id := checkClaudeWinner(t, service, opts, phase, session, project); phase != "cold" && id != initial {
			t.Errorf("%s: fixed row changed %q -> %q", phase, initial, id)
		}
	}
}

func TestClaudeWinnerConvergesAcrossScanOrders(t *testing.T) {
	// Separate databases per case, one verified recycle operation per matrix.
	parent := testutil.RecycledTempDir(t)
	for _, order := range []string{"azm", "amz", "mza", "maz", "zam", "zma"} {
		t.Run(order, func(t *testing.T) {
			checkClaudeCycles(t, filepath.Join(parent, order), order, false)
		})
	}
}

func TestClaudeWinnerLegacyReplaysOnlyWhenProven(t *testing.T) {
	parent := testutil.RecycledTempDir(t)
	for _, mode := range []string{"complete", "missing", "disabled", "contradictory"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(parent, mode)
			opts := claudeWinnerOptions(t, root, "owned")
			ctx := t.Context()
			path := func(letter string) string { return filepath.Join(root, "logs", letter+".jsonl") }
			seed := portService(t)
			for _, letter := range []string{"a", "z", "m"} {
				portWrite(t, path(letter), claudeWinnerLine("s", "C:/"+letter, map[string]int{"a": 2, "m": 5, "z": 7}[letter], false))
				got, err := seed.Summary(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				seed.Release(got.QueryID)
			}
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}
			parseKey := func(file, project string, in int) string {
				read, err := claude.Parse(strings.NewReader(claudeWinnerLine("s", project, in, false)), file, filepath.Dir(file), nil)
				if err != nil || len(read.Events) != 1 {
					t.Fatalf("fixture %+v / %v", read, err)
				}
				return read.Events[0].NativeSourceKey()
			}
			historyPath := filepath.Join(opts.DataDir, "history.db")
			db, err := sqliteengine.OpenReadWrite(historyPath, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			// v7 kept the a source key and the m payload after reading a,z,m.
			exec("UPDATE usage_events SET input_tokens='5',output_tokens='5',project_key='C:/m',session_initial_cwd='C:/m',event_cwd='C:/m'")
			exec("DELETE FROM history_meta WHERE key LIKE 'claude_winner_key:%'")
			exec("UPDATE source_files SET context_revision=? WHERE app='claude-code'", fmt.Sprintf("%d|%s", report.ParseRulesRevision, claude.DisabledMapping().Revision()))
			if mode != "complete" {
				extra := filepath.Join(root, "zz", "prior.jsonl")
				if mode == "disabled" {
					portWrite(t, extra, claudeWinnerLine("s", "C:/held", 9, false))
				}
				if mode == "contradictory" {
					extra = path("z")
				}
				exec("INSERT INTO event_origins(event_id,origin_kind,origin_key,app,parser_revision) VALUES(1,'native_file',?,'claude-code',3)", parseKey(extra, "C:/held", 9))
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			backups := func() int {
				found, err := filepath.Glob(historyPath + ".correction-backup-*")
				if err != nil {
					t.Fatal(err)
				}
				return len(found)
			}
			initialBackups := backups()
			oldSources := evidenceTree(t, filepath.Join(root, "logs"))
			for _, phase := range []string{"ordinary", "restart", "rescan"} {
				service := portService(t)
				opts.Refresh = phase == "rescan"
				if mode == "complete" {
					checkClaudeWinner(t, service, opts, phase, "s", "C:/z")
				} else {
					got, err := service.Summary(ctx, opts)
					if err != nil {
						t.Fatal(err)
					}
					if got.Totals.Requests != 1 || got.Totals.CostUSD.String() != "0.000015" || !strings.Contains(strings.Join(got.Warnings, " "), "Claude Code") {
						t.Errorf("%s unproven correction or missing warning: %+v / %v", phase, got.Totals, got.Warnings)
					}
					service.Release(got.QueryID)
				}
				if err := service.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if !sameHashes(oldSources, evidenceTree(t, filepath.Join(root, "logs"))) {
				t.Error("source was changed")
			}
			want := initialBackups
			if mode == "complete" {
				want++
			}
			if count := backups(); count != want {
				t.Errorf("backups=%d, want %d", count, want)
			}
			ro, err := sqliteengine.OpenReadOnly(historyPath, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer ro.Close()
			var key string
			var origins, aliases int
			err = ro.QueryRowContext(ctx, "SELECT event_key,(SELECT count(*) FROM event_origins WHERE event_id=1),(SELECT count(*) FROM event_aliases WHERE event_id=1) FROM usage_events WHERE id=1").Scan(&key, &origins, &aliases)
			if err != nil || key != parseKey(path("a"), "C:/a", 2) || aliases != 1 || origins < 3 {
				t.Errorf("anchor=%q origins=%d aliases=%d / %v", key, origins, aliases, err)
			}
			if mode == "complete" {
				var winner string
				if err := ro.QueryRowContext(ctx, "SELECT value FROM history_meta WHERE key='claude_winner_key:1'").Scan(&winner); err != nil || winner != parseKey(path("z"), "C:/z", 7) {
					t.Errorf("winner=%q / %v", winner, err)
				}
			}
		})
	}
}

func TestClaudeWinnerNumericLinesAndFreshness(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	opts := claudeWinnerOptions(t, root, "owned")
	file := filepath.Join(root, "logs", "one.jsonl")
	const project = "C:/z"
	// Native keys carry the zero-based line number. Cross 9 -> 10.
	first := strings.Repeat("{\"type\":\"user\",\"sessionId\":\"s\"}\n", 9) + claudeWinnerLine("s", project, 2, false)
	portWrite(t, file, first)
	service := portService(t)
	before, err := service.Summary(t.Context(), opts)
	if err != nil || before.Totals.Tokens.Input.String() != "2" {
		t.Fatalf("%+v / %v", before.Totals, err)
	}
	defer service.Release(before.QueryID)
	portWrite(t, file, first+claudeWinnerLine("s", project, 7, false))
	checkClaudeWinner(t, service, opts, "line 10", "s", project)
	oldPage, err := service.QueryEvents(t.Context(), before.QueryID, query.EventFilter{})
	if err != nil || len(oldPage.Rows) != 1 || oldPage.Rows[0].Input.String() != "2" {
		t.Fatalf("old page: %+v / %v", oldPage, err)
	}
	newer := strings.Replace(portClaudeLine("message", 1, "D:/new"), "15:00:00", "15:00:01", 1)
	portWrite(t, filepath.Join(root, "logs", "a.jsonl"), newer)
	for _, stage := range []string{"later", "older", "rescan"} {
		if stage == "older" {
			portWrite(t, filepath.Join(root, "logs", "z.jsonl"), portClaudeLine("message", 100, "D:/old"))
		}
		opts.Refresh = stage == "rescan"
		got, err := service.Summary(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		service.Release(got.QueryID)
		if got.Totals.Requests != 1 || got.Totals.Tokens.Total().String() != "2" || got.Totals.CostUSD.String() != "0.000003" {
			t.Errorf("%s: timestamp did not outrank volume: %+v", stage, got.Totals)
		}
	}
}
