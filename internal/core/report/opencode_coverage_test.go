package report

import (
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const openCodeTotalsSQL = `ALTER TABLE session_v2 ADD COLUMN fork_session_id TEXT;
ALTER TABLE session_v2 ADD COLUMN tokens_input INTEGER DEFAULT 40;
ALTER TABLE session_v2 ADD COLUMN tokens_output INTEGER DEFAULT 8;
ALTER TABLE session_v2 ADD COLUMN tokens_reasoning INTEGER DEFAULT 4;
ALTER TABLE session_v2 ADD COLUMN tokens_cache_write INTEGER DEFAULT 10;
ALTER TABLE session_v2 ADD COLUMN tokens_cache_read INTEGER DEFAULT 18;`

func TestOpenCodeSessionBalanceAndLateDetail(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "opencode.db")
	updateRepairFixture(t, path, openCodeSQL+openCodeTotalsSQL)
	app := model.OpenCode
	opts := SummaryOptions{DataDir: filepath.Join(root, "state"), SourcePlans: []SourcePlan{{Agent: app, Root: path}}, Agent: &app}
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	ctx := t.Context()
	check := func(total, delta string, n uint64) SummaryReport {
		t.Helper()
		s, err := svc.Summary(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		g := s.Totals
		if g.Requests != n || g.Tokens.Total().String() != total || g.SessionBalance.Total().String() != delta || len(s.OpenCodeDiagnostics) != 0 {
			t.Fatalf("want %s + included %s: %+v %v", total, delta, g, s.Warnings)
		}
		page, err := svc.QueryEvents(ctx, s.QueryID, query.EventFilter{})
		if err != nil || page.Total != n || uint64(len(page.Rows)) != n {
			t.Fatalf("page=%+v %v", page, err)
		}
		return s
	}
	for _, by := range []aggregate.GroupBy{aggregate.ByDay, aggregate.ByProject, aggregate.ByModel, aggregate.ByAgent} {
		opts.By = by
		s := check("80", "20", 3)
		var sum model.BigTokenCounts
		for _, g := range s.DataGroups() {
			sum = sum.Add(g.Tokens)
		}
		want := "60"
		if by == aggregate.ByAgent {
			want = "80"
		}
		if sum.Total().String() != want || s.Totals.SessionBalance != (model.TokenCounts{Input: 10, Output: 3, CacheWrite: 1, CacheRead: 6}).ToBig() || !s.Totals.CostPartiallyUnknown {
			t.Fatalf("%s %+v", by, s)
		}
		svc.Release(s.QueryID)
	}
	opts.Rollups = DetailOnly
	svc.Release(check("60", "0", 3).QueryID)
	opts.Rollups = RollupsAuto
	from, to := "2023-12-30", "2024-01-02"
	opts.Range.From, opts.Range.To = &from, &to
	svc.Release(check("60", "0", 3).QueryID)
	opts.Range.From, opts.Range.To = nil, nil
	old := check("80", "20", 3)
	updateRepairFixture(t, path, `UPDATE session_v2 SET tokens_input=45`)
	svc.Release(check("85", "25", 3).QueryID)
	before, err := svc.QuerySummary(ctx, old.QueryID)
	if err != nil || before.Totals.Tokens.Total().String() != "80" {
		t.Fatalf("old snapshot changed %v %v", before, err)
	}
	svc.Release(old.QueryID)
	updateRepairFixture(t, path, `INSERT INTO event VALUES('late','s',10,1704067201000,'session.usage.recorded.1','{"sessionID":"s","source":"title","tokens":{"input":15,"output":2,"reasoning":1,"cache":{"write":1,"read":6}}}')`)
	svc.Release(check("85", "0", 4).QueryID)
	updateRepairFixture(t, path, `DELETE FROM event; DELETE FROM session_message WHERE id='a'`)
	opts.Refresh = true
	svc.Release(check("85", "0", 4).QueryID)
	opts.Agent = nil
	opts.DisabledApps.Set(app, true)
	svc.Release(check("0", "0", 0).QueryID)
}

func TestOpenCodeCounterGuardsAndCopies(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	a, b := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
	opts := SummaryOptions{DataDir: filepath.Join(root, "state"), SourcePlans: []SourcePlan{{Agent: model.OpenCode, Root: a}, {Agent: model.OpenCode, Root: b}}}
	for _, p := range []string{a, b} {
		updateRepairFixture(t, p, openCodeSQL+openCodeTotalsSQL)
	}
	verify := func(want string, warning bool) {
		t.Helper()
		s := repairSummary(t, opts)
		if s.Totals.Tokens.Total().String() != want || s.Totals.Requests != 3 || (len(s.OpenCodeDiagnostics) > 0) != warning {
			t.Fatalf("expected %s %t: %+v %v", want, warning, s.Totals, s.OpenCodeDiagnostics)
		}
	}
	verify("80", false)
	updateRepairFixture(t, b, `UPDATE session_v2 SET tokens_input=42`)
	verify("60", true)
	opts.SourcePlans = opts.SourcePlans[:1]
	verify("80", false)
	updateRepairFixture(t, a, `UPDATE session_v2 SET tokens_input=39`)
	verify("60", true)
	updateRepairFixture(t, a, `UPDATE session_v2 SET tokens_input=50,tokens_cache_read=11`)
	verify("60", true)
	updateRepairFixture(t, a, `UPDATE session_v2 SET tokens_cache_read=18`)
	verify("90", false)
	updateRepairFixture(t, a, `UPDATE session_v2 SET tokens_cache_read=-1`)
	verify("60", true)
	updateRepairFixture(t, a, `UPDATE session_v2 SET tokens_cache_read=18`)
	verify("90", false)
	updateRepairFixture(t, a, `ALTER TABLE session_v2 DROP COLUMN tokens_input`)
	verify("60", true)
	updateRepairFixture(t, a, `ALTER TABLE session_v2 ADD COLUMN tokens_input INTEGER DEFAULT 50`)
	verify("90", false)
	opts.SourcePlans = []SourcePlan{}
	verify("90", false)
}
