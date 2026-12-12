//go:build windows

package integration_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/codebuddy"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const codeBuddyRepairLine = "{\"type\":\"message\",\"role\":\"assistant\",\"sessionId\":\"cb-repair\",\"timestamp\":1791900000123,\"cwd\":\"C:/work/known\",\"providerData\":{\"messageId\":\"same-step\",\"stepSeq\":1,\"model\":\"sample-model\",\"usage\":{\"inputTokens\":%d,\"outputTokens\":%d}}}\n"

type codeBuddyRepairInput struct {
	root, file, text, key string
}

func codeBuddyRepairFiles(t *testing.T, root string, directories map[string]string) map[string]codeBuddyRepairInput {
	t.Helper()
	files := make(map[string]codeBuddyRepairInput)
	var keys []string
	for i, name := range []string{"a", "m", "n", "y", "z"} {
		input := []int{2, 4, 7, 5, 7}[i]
		projects := filepath.Join(root, name, "projects")
		file := filepath.Join(projects, "p", "main.jsonl")
		line := fmt.Sprintf(codeBuddyRepairLine, input, 10-input)
		if project := directories[name]; project != "" {
			line = strings.Replace(line, "C:/work/known", project, 1)
		}
		observed, err := codebuddy.Parse(strings.NewReader(line), file, projects)
		if err != nil || len(observed.Events) != 1 {
			t.Fatalf("proof fixture did not parse: %+v / %v", observed, err)
		}
		key := observed.Events[0].NativeSourceKey()
		files[name] = codeBuddyRepairInput{projects, file, line, key}
		keys = append(keys, key)
	}
	if !slices.IsSorted(keys) {
		t.Fatalf("source keys must sort a < m < n < y < z: %v", keys)
	}
	return files
}

func TestCodeBuddyCLILegacyWinnerSurvivesRootChanges(t *testing.T) {
	for _, tc := range []struct {
		name              string
		rounds            [][]string
		legacyPayload     string
		legacyWinnerFloor string
		v2Fingerprints    bool
		wantProject       string
	}{
		{"n_then_y", [][]string{{"n"}, {"y"}}, "m", "", false, ""},
		{"y_then_n", [][]string{{"y"}, {"n"}}, "m", "", false, ""},
		{"n_and_y", [][]string{{"n", "y"}}, "m", "", false, ""},
		{"y_and_n", [][]string{{"y", "n"}}, "m", "", false, ""},
		{"lower_saved_winner", [][]string{{"y"}}, "n", "n", false, ""},
		{"v2_fingerprints", [][]string{{"n", "y"}}, "y", "y", true, ""},
		{"cold", [][]string{{"a", "z", "m", "n", "y"}}, "", "", false, ""},
		{"project_n_then_y", [][]string{{"n"}, {"y"}}, "m", "", false, "C:/original"},
		{"project_y_then_n", [][]string{{"y"}, {"n"}}, "m", "", false, "C:/original"},
		{"project_same_batch", [][]string{{"y", "n"}}, "m", "", false, "C:/original"},
		{"project_cold", [][]string{{"a", "z", "m", "n", "y"}}, "", "", false, "C:/original"},
		{"project_actual_winner", [][]string{{"y"}, {"n"}, {"z"}}, "m", "", false, "E:/actual"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := testutil.RecycledTempDir(t)
			data := filepath.Join(root, "owned")
			var directories map[string]string
			if tc.wantProject != "" {
				directories = map[string]string{"a": "C:/original", "z": tc.wantProject, "m": "C:/original", "n": "C:/copy", "y": "D:/wrong"}
			}
			files := codeBuddyRepairFiles(t, root, directories)
			portWrite(t, filepath.Join(data, "pricing-modelsdev.json"),
				"{\"v\":2,\"synced_at\":\"t\",\"entries\":[{\"id\":\"sample-model\",\"input\":1,\"output\":2}]}")
			writeFiles := func(names ...string) {
				for _, name := range names {
					f := files[name]
					portWrite(t, f.file, f.text)
				}
			}
			options := func(names ...string) report.SummaryOptions {
				var plans []report.SourcePlan
				for _, name := range names {
					plans = append(plans, report.SourcePlan{Agent: model.CodeBuddyCLI, Root: files[name].root})
				}
				opts := portReportOptions(data, plans)
				agent := model.CodeBuddyCLI
				opts.Agent, opts.AcceptanceRoot = &agent, root
				opts.AsOf = time.UnixMilli(1791900000123).Add(time.Hour)
				return opts
			}
			var rowID int64
			historyPath := filepath.Join(data, "history.db")
			if tc.legacyPayload != "" {
				// Real collection supplies the schema, stable a key, alias and
				// optionally n/y fingerprints. Old z/m roots are never enabled.
				writeFiles("a")
				seed := portService(t)
				codeBuddySummary(t, seed, options("a"), false)
				if tc.v2Fingerprints {
					writeFiles("n", "y")
					codeBuddySummary(t, seed, options("n", "y"), false)
				}
				if err := seed.Close(); err != nil {
					t.Fatal(err)
				}
				db, err := sqliteengine.OpenReadWrite(historyPath, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				exec := func(statement string, args ...any) {
					t.Helper()
					if _, err := db.ExecContext(ctx, statement, args...); err != nil {
						t.Fatal(err)
					}
				}
				defer db.Close()
				if err := db.QueryRowContext(ctx, "SELECT id FROM usage_events WHERE event_key = ?", files["a"].key).Scan(&rowID); err != nil {
					t.Fatal(err)
				}
				buckets := map[string][2]string{"m": {"4", "6"}, "n": {"7", "3"}, "y": {"5", "5"}}[tc.legacyPayload]
				exec("UPDATE usage_events SET input_tokens = ?, output_tokens = ? WHERE id = ?", buckets[0], buckets[1], rowID)
				for _, name := range []string{"z", "m"} {
					exec("INSERT INTO event_origins (event_id, origin_kind, origin_key, app, parser_revision) VALUES (?, 'native_file', ?, 'codebuddy-cli', ?) ON CONFLICT DO NOTHING",
						rowID, files[name].key, 1)
				}
				if tc.legacyWinnerFloor != "" {
					exec("INSERT OR REPLACE INTO history_meta (key, value) VALUES (?, ?)",
						fmt.Sprintf("codebuddy_winner_key:%d", rowID), files[tc.legacyWinnerFloor].key)
				}
				if tc.v2Fingerprints {
					exec("UPDATE source_files SET context_revision = ? WHERE app = 'codebuddy-cli'",
						fmt.Sprintf("%d|codebuddy-v2", report.ParseRulesRevision))
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for i, round := range tc.rounds {
				if !tc.v2Fingerprints {
					writeFiles(round...)
				}
				service := portService(t)
				opts := options(round...)
				for range 2 {
					summary := codeBuddySummary(t, service, opts, false)
					if i == len(tc.rounds)-1 {
						assertCodeBuddyRepairedBuckets(t, service, summary)
						if tc.wantProject != "" {
							assertCodeBuddyProject(t, service, summary.QueryID, tc.wantProject)
						}
					}
					service.Release(summary.QueryID)
				}
				if err := service.Close(); err != nil {
					t.Fatal(err)
				}
			}
			db, err := sqliteengine.OpenReadOnly(historyPath, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var id int64
			var anchor, key string
			if err := db.QueryRowContext(ctx, "SELECT id, event_key FROM usage_events WHERE app = 'codebuddy-cli'").Scan(&id, &anchor); err != nil {
				t.Fatal(err)
			}
			if tc.legacyPayload != "" {
				if id != rowID || anchor != files["a"].key {
					t.Errorf("lost durable id or anchor: %d / %s (previous %d / %s)", id, anchor, rowID, files["a"].key)
				}
				if err := db.QueryRowContext(ctx, "SELECT value FROM history_meta WHERE key = ?", fmt.Sprintf("codebuddy_winner_key:%d", id)).Scan(&key); err != nil || key != files["z"].key {
					t.Errorf("want recovered z winner: %q / %v", key, err)
				}
			} else if anchor != files["z"].key {
				t.Errorf("cold scan must anchor its actual winner: %q", anchor)
			}
			var aliases, origins int
			err = db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM event_aliases WHERE event_id = ? AND identity_scheme = 'codebuddy-step'), (SELECT count(*) FROM event_origins WHERE event_id = ? AND origin_kind = 'native_file')", id, id).Scan(&aliases, &origins)
			wantOrigins := 5
			if tc.name == "lower_saved_winner" {
				wantOrigins = 4 // only y was re-read
			}
			if err != nil || aliases != 1 || origins != wantOrigins {
				t.Errorf("expected one step and %d physical origins, got aliases=%d origins=%d, %v", wantOrigins, aliases, origins, err)
			}
			if tc.v2Fingerprints {
				var revised int
				err = db.QueryRowContext(ctx, "SELECT count(*) FROM source_files WHERE context_revision = ? AND observations = 2 AND root IN (?, ?)",
					fmt.Sprintf("%d|%s", report.ParseRulesRevision, codebuddy.ParseRevision), strings.ToLower(files["n"].root), strings.ToLower(files["y"].root)).Scan(&revised)
				if err != nil || revised != 2 {
					t.Errorf("n/y did not register current fingerprints: %d / %v", revised, err)
				}
				var old string
				err = db.QueryRowContext(ctx, "SELECT context_revision FROM source_files WHERE root = ?", strings.ToLower(files["a"].root)).Scan(&old)
				if err != nil || old != fmt.Sprintf("%d|codebuddy-v2", report.ParseRulesRevision) {
					t.Errorf("disabled root was unexpectedly read: %q / %v", old, err)
				}
			}
		})
	}
}

func assertCodeBuddyRepairedBuckets(t *testing.T, service *report.Service, summary report.SummaryReport) {
	t.Helper()
	if counts := summary.Totals.Tokens; summary.Totals.Requests != 1 || counts.Input.String() != "7" ||
		counts.Output.String() != "3" || counts.CacheRead.String() != "0" || counts.CacheWrite.String() != "0" ||
		summary.Totals.CostUSD.String() != "0.000013" {
		t.Errorf("summary requests=%d tokens=%+v cost=%s; want one 7/3 with no cache at 0.000013 USD",
			summary.Totals.Requests, counts, summary.Totals.CostUSD)
	}
	page, err := service.QueryEvents(t.Context(), summary.QueryID, query.EventFilter{})
	if err != nil || len(page.Rows) != 1 || page.Total != 1 {
		t.Fatalf("request details: %+v / %v", page, err)
	}
	row := page.Rows[0]
	if row.Input.String() != "7" || row.Output.String() != "3" || row.CacheRead.String() != "0" || row.CacheWrite.String() != "0" ||
		row.CostUSD == nil || row.CostUSD.String() != "0.000013" || row.CostBreakdown == nil {
		t.Errorf("request buckets or detailed price disagree: %+v", row)
	}
	if row.CostBreakdown != nil {
		got := map[pricing.CostLineKind]string{}
		for _, line := range row.CostBreakdown.Lines {
			got[line.Kind] = line.Subtotal.String()
		}
		if got[pricing.CostInput] != "0.000007" || got[pricing.CostOutput] != "0.000006" {
			t.Errorf("billing lines: %+v; want input 0.000007 and output 0.000006", got)
		}
	}
}

func assertCodeBuddyProject(t *testing.T, s *report.Service, id, want string) {
	t.Helper()
	page, err := s.QueryEvents(t.Context(), id, query.EventFilter{})
	if err != nil || len(page.Rows) != 1 {
		t.Fatalf("missing CodeBuddy request: %+v / %v", page, err)
	}
	row := page.Rows[0]
	load := func(value *string) string {
		if value != nil {
			return *value
		}
		return "<nil>"
	}
	if initial, cwd := load(row.SessionInitialCWD), load(row.EventCWD); row.Project != want || initial != want || cwd != want {
		t.Errorf("project / initial / event cwd = %q / %q / %q; want all %q", row.Project, initial, cwd, want)
	}
	for _, project := range []string{want, "D:/wrong", "C:/copy"} {
		page, err := s.QueryEvents(t.Context(), id, query.EventFilter{Project: &project})
		var count uint64
		if project == want {
			count = 1
		}
		if err != nil || page.Total != count {
			t.Errorf("project filter %q returned %d / %v; want %d", project, page.Total, err, count)
		}
	}
}

func TestCodeBuddyCLICorrectionKeepsFrozenRequestCursor(t *testing.T) {
	ctx := t.Context()
	root := testutil.RecycledTempDir(t)
	data := filepath.Join(root, "owned")
	files := codeBuddyRepairFiles(t, root, nil)
	a, n := files["a"], files["n"]
	later := strings.NewReplacer("1791900000123", "1791900001123", "same-step", "later-step").
		Replace(fmt.Sprintf(codeBuddyRepairLine, 1, 1))
	portWrite(t, a.file, a.text+later)
	portWrite(t, n.file, n.text)
	portWrite(t, filepath.Join(data, "pricing-modelsdev.json"),
		"{\"v\":2,\"synced_at\":\"t\",\"entries\":[{\"id\":\"sample-model\",\"input\":1,\"output\":2}]}")
	agent := model.CodeBuddyCLI
	opts := portReportOptions(data, []report.SourcePlan{{Agent: agent, Root: a.root}})
	opts.Agent, opts.AcceptanceRoot = &agent, root
	opts.AsOf = time.UnixMilli(1791900000123).Add(time.Hour)
	s := portService(t)
	old := codeBuddySummary(t, s, opts, false)
	defer s.Release(old.QueryID)
	if old.Totals.Requests != 2 || old.Totals.CostUSD.String() != "0.000021" {
		t.Fatalf("initial summary = requests %d, cost %s", old.Totals.Requests, old.Totals.CostUSD)
	}
	limit := 1
	first, err := s.QueryEvents(ctx, old.QueryID, query.EventFilter{Limit: &limit})
	if err != nil || len(first.Rows) != 1 || !strings.Contains(first.Rows[0].RecordID, "later-step") {
		t.Fatalf("expected the later request first, got %+v / %v", first, err)
	}
	cursor := first.Rows[0].Cursor
	opts.SourcePlans = []report.SourcePlan{{Agent: agent, Root: n.root}}
	fresh := codeBuddySummary(t, s, opts, false)
	defer s.Release(fresh.QueryID)
	if fresh.Totals.Requests != 2 || fresh.Totals.CostUSD.String() != "0.000016" {
		t.Fatalf("fresh summary = requests %d, cost %s", fresh.Totals.Requests, fresh.Totals.CostUSD)
	}
	frozen, err := s.QueryEvents(ctx, old.QueryID, query.EventFilter{Limit: &limit, Before: &cursor})
	if err != nil || frozen.Total != 2 || len(frozen.Rows) != 1 {
		t.Fatalf("old cursor failed after write: %+v / %v", frozen, err)
	}
	durable := frozen.Rows[0]
	if !strings.Contains(durable.RecordID, "same-step") || durable.Input.String() != "2" || durable.Output.String() != "8" ||
		durable.CostUSD == nil || durable.CostUSD.String() != "0.000018" {
		t.Fatalf("old cursor lost frozen metering: %+v", durable)
	}
	current, err := s.QueryEvents(ctx, fresh.QueryID, query.EventFilter{})
	if err != nil || len(current.Rows) != 2 || current.Total != 2 ||
		current.Rows[1].RowID != durable.RowID || current.Rows[1].Input.String() != "7" ||
		current.Rows[1].Output.String() != "3" || current.Rows[1].CostUSD == nil ||
		current.Rows[1].CostUSD.String() != "0.000013" {
		t.Errorf("fresh request did not update in place: %+v / %v", current, err)
	}
}
