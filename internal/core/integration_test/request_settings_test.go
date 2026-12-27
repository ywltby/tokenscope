package integration_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestRequestSettingsV13BackfillPreservesUsage(t *testing.T) {
	ctx := t.Context()
	root := testutil.RecycledTempDir(t)
	opts := claudeWinnerOptions(t, root, "data")
	claude := filepath.Join(root, "logs", "reply.jsonl")
	dsh, codex := filepath.Join(root, "dsh"), filepath.Join(root, "codex")
	opts.SourcePlans = append(opts.SourcePlans, report.SourcePlan{Agent: model.DeepSeekHarness, Root: dsh}, report.SourcePlan{Agent: model.Codex, Root: codex})
	terminal := claudeWinnerLine("s", "C:/a", 9, false)
	start := strings.NewReplacer(`"type":"assistant"`, `"type":"assistant","effort":"low","perTurnEffort":"max"`, `"usage":{`, `"usage":{"speed":"fast",`, `T15:00:00Z`, `T14:59:00Z`).Replace(terminal)
	portWrite(t, claude, start+terminal)
	portWrite(t, filepath.Join(dsh, "p", "s", "session.v4.jsonl"), `{"type":"session","id":"dsh","version":4,"isSeeded":false}
{"type":"request/header","seq":0,"data":{"header":{"config":{"model":"claude-sonnet-4-5","reasoningEffort":"high"}}}}
{"type":"assistant/message","seq":1,"time":1783785610000,"data":{"turn":1,"step":1,"usage":{"inputTokens":10,"outputTokens":2}}}
`)
	at := time.Date(2026, 7, 11, 16, 1, 0, 0, time.UTC)
	u := codexPortUsage{input: 5, output: 3, total: 8}
	lines := append(codexPortStart(at, "codex", "claude-sonnet-4-5"),
		codexPortMakeLine(at, "turn_context", map[string]any{"model": "claude-sonnet-4-5", "service_tier": "priority", "effort": "xhigh"}),
		codexPortCount(at, u, u))
	portWrite(t, filepath.Join(codex, "rollout-log.jsonl"), string(codexPortJSONL(t, lines)))
	want := map[model.AgentKind]model.RequestSettings{
		model.ClaudeCode:      {SpeedTier: "Fast", ReasoningEffort: "max"},
		model.DeepSeekHarness: {ReasoningEffort: "high"},
		model.Codex:           {SpeedTier: "Fast", ReasoningEffort: "xhigh"},
	}
	var first report.SummaryReport
	var original []query.EventRow
	check := func(phase string) {
		t.Helper()
		s := portService(t)
		defer s.Close()
		r, err := s.Summary(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		page, err := s.QueryEvents(ctx, r.QueryID, query.EventFilter{})
		s.Release(r.QueryID)
		if err != nil || len(page.Rows) != 3 || r.Totals.Requests != 3 || r.Totals.Tokens.Total().String() != "30" || r.Totals.CostUSD.String() != "0.000036" {
			t.Fatalf("%s: %+v / %+v / %v", phase, r.Totals, page.Rows, err)
		}
		for j, row := range page.Rows {
			if row.RequestSettings != want[row.Agent] {
				t.Fatalf("%s: %s got %+v", phase, row.Agent, row.RequestSettings)
			}
			page.Rows[j].Cursor = ""
		}
		if original == nil {
			first, original = r, page.Rows
			return
		}
		if !reflect.DeepEqual(original, page.Rows) || !reflect.DeepEqual(first.Totals, r.Totals) || !reflect.DeepEqual(first.Groups, r.Groups) {
			t.Fatalf("%s changed facts: %+v", phase, page.Rows)
		}
	}
	check("fresh")
	editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
		_, err := db.ExecContext(ctx, `UPDATE usage_events SET speed_tier='',reasoning_effort='' WHERE app<>'codex';
			ALTER TABLE usage_events RENAME COLUMN speed_tier TO codex_speed_tier;
			ALTER TABLE usage_events RENAME COLUMN reasoning_effort TO codex_reasoning_effort;
			ALTER TABLE usage_events DROP COLUMN effort_from_ccs;
			ALTER TABLE event_file_observations DROP COLUMN reasoning_effort;
			UPDATE source_files SET context_revision=replace(replace(context_revision,'claude-settings-v6','claude-terminal-v5'),'dsh-settings-v2','dsh-v1');
			CREATE TRIGGER stop_settings BEFORE UPDATE OF context_revision ON source_files
			BEGIN SELECT RAISE(ABORT, 'stop settings'); END;
			PRAGMA user_version=13;`)
		if err != nil {
			t.Fatal(err)
		}
	})
	s := portService(t)
	if _, _, err := s.CollectOnly(ctx, opts); err == nil || !strings.Contains(err.Error(), "stop settings") {
		t.Fatalf("expected registration failure: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(opts.DataDir, "history.db.backup-v13")); err != nil {
		t.Fatal(err)
	}
	editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
		var n int
		err := db.QueryRowContext(ctx, `SELECT count(*) FROM usage_events WHERE reasoning_effort<>''`).Scan(&n)
		if err != nil || n != 1 {
			t.Fatalf("rollback: %d / %v", n, err)
		}
		if _, err = db.ExecContext(ctx, `DROP TRIGGER stop_settings`); err != nil {
			t.Fatal(err)
		}
	})
	check("retry")
	check("restart")
	editPositionFixture(t, opts.DataDir, func(db *sql.DB) {
		var n int
		err := db.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE observations=CASE WHEN app='codex' THEN 1 ELSE 2 END`).Scan(&n)
		if err != nil || n != 3 {
			t.Fatalf("replayed wrong sources: %d / %v", n, err)
		}
	})
	opts.Refresh = true
	check("forced")
	for i := range opts.SourcePlans {
		opts.SourcePlans[i].Root = filepath.Join(root, "gone", opts.SourcePlans[i].Agent.String())
	}
	check("missing")
}
