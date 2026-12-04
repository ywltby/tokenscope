package integration_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// workbuddy_app_identity.rs: prove persistent wire IDs, separate same-identity
// aliases, idempotence and filtered reads after reopening the same file.
func TestPortWorkBuddyAppIdentityAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(testutil.RecycledTempDir(t), "history.db")
	at := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	wb := []model.AgentKind{model.WorkBuddy, model.WorkBuddyAI}
	session, msg, project := "shared-sess", "shared-msg", "C:/synthetic/demo"
	h, err := history.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	}()
	writes := []history.EventWrite{}
	for _, a := range wb {
		writes = append(writes, history.EventWrite{EventKey: a.String() + ":synthetic", App: a, TS: at, ObservedAt: at,
			ModelRaw: "deepseek-v4.1-flash", ModelIdentity: "deepseekv41flash", SessionID: &session, RecordID: &msg,
			ProjectKey: &project, SessionInitialCWD: &project, EventCWD: &project, Precedence: history.NativeLog,
			Tokens:  model.TokenCounts{Input: 100, Output: 20, CacheRead: 50},
			Aliases: []history.EventAlias{{App: a, Scheme: "workbuddy-message", Value: session + "|" + msg}}})
	}
	got, err := h.WriteCollected(ctx, writes, nil)
	if err != nil || got.Inserted != 2 {
		t.Fatalf("initial writes: %+v %v", got, err)
	}
	got, err = h.WriteCollected(ctx, writes, nil)
	if err != nil || got.Inserted != 0 || got.Unchanged != 2 {
		t.Fatalf("idempotent writes: %+v %v", got, err)
	}
	if err = h.Close(); err != nil {
		t.Fatal(err)
	}
	h, err = history.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	s, err := h.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rr := func(kind *model.AgentKind) []string {
		t.Helper()
		var apps []string
		err := s.ForEachRowBatchWindow(ctx, history.RowWindow{App: kind}, 1, func(rows []history.Row) error {
			for _, r := range rows {
				if r.SessionID == nil || *r.SessionID != session || r.RecordID == nil || *r.RecordID != msg ||
					r.ProjectKey == nil || *r.ProjectKey != project || r.InputTokens != "100" || r.OutputTokens != "20" || r.CacheReadTokens != "50" {
					return fmt.Errorf("persisted distinct app identity lost: %+v", r)
				}
				apps = append(apps, r.App)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return apps
	}
	if got := rr(nil); !slices.Equal(got, []string{"workbuddy", "workbuddy-ai"}) {
		t.Fatalf("combined apps: %v", got)
	}
	for _, a := range wb {
		if got := rr(&a); !slices.Equal(got, []string{a.String()}) {
			t.Fatalf("filtered %s: %v", a, got)
		}
	}
}

// project_alias_cross_agent.rs and merged_project_drilldown: the project
// label isn't identity. Alternate spellings of one Windows path merge, while
// two independent paths with the same basename never merge.
func TestPortProjectPathAliasesAndCrossAgentDrill(t *testing.T) {
	ctx := context.Background()
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("same_path_%t", same), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			data, cl, cx := filepath.Join(root, "owned"), filepath.Join(root, "claude"), filepath.Join(root, "codex")
			// Parsed as a project label only. The collectors never access it.
			claudeCWD := `c:\synthetic\org\repo`
			codexCWD := "file:///C:/synthetic/org/repo"
			other := "C:/synthetic/other/repo"
			if !same {
				codexCWD = "file:///C:/synthetic/other/repo"
			}
			portWrite(t, filepath.Join(cl, "project", "session.jsonl"), fmt.Sprintf(`{"type":"assistant","sessionId":"shared","timestamp":"2026-06-02T08:00:00Z","cwd":%q,"message":{"id":"same","model":"sample","usage":{"input_tokens":40,"output_tokens":10}}}`, claudeCWD)+"\n")
			portWrite(t, filepath.Join(cx, "2026", "06", "02", "rollout-fixture.jsonl"), fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-06-02T10:01:00Z","payload":{"id":"codex-s","cwd":%q}}`, codexCWD)+"\n"+
				`{"type":"turn_context","timestamp":"2026-06-02T10:02:00Z","payload":{"model":"sample"}}`+"\n"+
				`{"type":"event_msg","timestamp":"2026-06-02T10:03:00Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":60,"output_tokens":15,"total_tokens":75}}}}`+"\n")
			s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return portFrozenClock }})
			defer s.Close()
			opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: cl}, {Agent: model.Codex, Root: cx}})
			opts.By = aggregate.ByProject
			h, err := s.QueryBegin(ctx, opts, true)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Release(h.QueryID)
			summary, err := s.QuerySummary(ctx, h.QueryID)
			if err != nil || summary.Totals.Requests != 2 || summary.Totals.Tokens.Input.String() != "100" || summary.Totals.Tokens.Output.String() != "25" {
				t.Fatalf("summary=%+v %v", summary.Totals, err)
			}
			target := "C:/synthetic/org/repo"
			groupCounts := map[string]uint64{}
			for _, g := range summary.Groups {
				groupCounts[g.Key] = g.Requests
			}
			want := uint64(1)
			if same {
				want = 2
			}
			if groupCounts[target] != want || (!same && groupCounts[other] != 1) || (same && groupCounts[other] != 0) {
				t.Fatalf("project identity %v", groupCounts)
			}
			size := 1
			filter := query.EventFilter{Limit: &size, Project: &target}
			p, err := s.QueryEvents(ctx, h.QueryID, filter)
			if err != nil || p.Total != want || len(p.Rows) != 1 || p.Rows[0].Project != target {
				t.Fatalf("first project page %+v %v", p, err)
			}
			first := model.ClaudeCode
			if same {
				first = model.Codex
			}
			if p.Rows[0].Agent != first {
				t.Fatalf("wrong newest project event %+v", p.Rows[0])
			}
			filter.Before = &p.Rows[0].Cursor
			next, err := s.QueryEvents(ctx, h.QueryID, filter)
			if err != nil || next.Total != want {
				t.Fatalf("next project page %+v %v", next, err)
			}
			if same && (len(next.Rows) != 1 || next.Rows[0].Agent != model.ClaudeCode || next.Rows[0].Project != target || p.Rows[0].RowID == next.Rows[0].RowID) {
				t.Fatalf("missing distinct Claude row %+v", next.Rows)
			}
			if !same && len(next.Rows) != 0 {
				t.Fatalf("other same-basename project leaked into drill %+v", next.Rows)
			}
		})
	}
}
