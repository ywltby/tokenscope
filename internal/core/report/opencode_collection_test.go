package report

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const openCodeSQL = `CREATE TABLE session_v2(id TEXT PRIMARY KEY,directory TEXT,time_created INTEGER);
CREATE TABLE session_message(id TEXT PRIMARY KEY,session_id TEXT,type TEXT,seq INTEGER,time_created INTEGER,time_updated INTEGER,data TEXT);
CREATE TABLE event(id TEXT PRIMARY KEY,aggregate_id TEXT,seq INTEGER,created INTEGER,type TEXT,data TEXT);
INSERT INTO session_v2 VALUES('s','C:/demo',1);
INSERT INTO session_message VALUES
 ('a','s','assistant',1,1704067199999,1704067200001,'{"time":{"completed":1704067200001},"model":{"id":"sample-RAW","variant":"high"},"tokens":{"input":10,"output":2,"reasoning":1,"cache":{"write":3,"read":4}}}'),
 ('b','s','assistant',2,1704067200000,1704067200002,'{"time":{"completed":1704067200002},"model":{"id":"unknown","variant":"default"},"tokens":{"input":10,"output":2,"reasoning":1,"cache":{"write":3,"read":4}}}'),
 ('c','s','compaction',3,1704067200010,1704067200011,'{"status":"completed","tokens":{"input":10,"output":2,"reasoning":1,"cache":{"write":3,"read":4}}}');`

func TestOpenCodeHistoryAndQueries(t *testing.T) {
	ctx := t.Context()
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "opencode.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(statement string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;" + openCodeSQL)
	tz := "UTC"
	app := model.OpenCode
	opts := SummaryOptions{DataDir: filepath.Join(root, "history"), SourcePlans: []SourcePlan{{Agent: app, Root: path}}, Timezone: &tz, Agent: &app}
	if err := os.Mkdir(opts.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opts.DataDir, "pricing.toml"), []byte("[[model]]\nprefix='sample'\ninput=1\noutput=2\ncache_write=3\ncache_read=4\n[[model]]\nprefix='unknown'\ninput=5\noutput=5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	check := func(n uint64, want string) SummaryReport {
		t.Helper()
		h, err := svc.QueryBegin(ctx, opts, true)
		if err != nil {
			t.Fatal(err)
		}
		summary, err := svc.QuerySummary(ctx, h.QueryID)
		if err != nil || summary.Totals.Requests != n || summary.Totals.Tokens.Total().String() != want {
			t.Fatalf("expected %d/%s got %+v err=%v warnings=%v", n, want, summary.Totals, err, summary.Warnings)
		}
		return summary
	}
	for by, groups := range map[aggregate.GroupBy]int{aggregate.ByDay: 2, aggregate.ByModel: 3, aggregate.ByAgent: 1, aggregate.ByProject: 1} {
		opts.By = by
		s := check(3, "60")
		if len(s.Groups) != groups+1 { // Each grouping ends with the total row.
			t.Fatalf("%s: %+v", by, s.Groups)
		}
		svc.Release(s.QueryID)
	}
	s := check(3, "60")
	limit := 1
	filter := query.EventFilter{Limit: &limit}
	for _, record := range []string{"c:c", "m:b", "m:a"} {
		page, err := svc.QueryEvents(ctx, s.QueryID, filter)
		if err != nil || len(page.Rows) != 1 {
			t.Fatalf("%+v %v", page, err)
		}
		row := page.Rows[0]
		if row.RecordID != record || row.Project != "C:/demo" || row.Agent != app || row.Output.String() != "3" {
			t.Fatal(row)
		}
		switch record {
		case "m:a":
			if row.Model != "sample-RAW" || row.RequestSettings.ReasoningEffort != "high" || row.CostUSD == nil || row.CostUSD.String() != "0.000041" {
				t.Fatalf("priced raw model: %+v", row)
			}
		case "m:b":
			if row.ModelMissing || row.CostUSD == nil || row.RequestSettings.ReasoningEffort != "" {
				t.Fatalf("literal unknown: %+v", row)
			}
		case "c:c":
			if !row.ModelMissing || row.CostUSD != nil {
				t.Fatalf("missing model: %+v", row)
			}
		}
		filter.Before = &row.Cursor
	}
	day := "2023-12-31"
	page, err := svc.QueryEvents(ctx, s.QueryID, query.EventFilter{Day: &day})
	if err != nil || len(page.Rows) != 1 || page.Rows[0].RecordID != "m:a" {
		t.Fatalf("day drill %+v %v", page, err)
	}
	svc.Release(s.QueryID)
	exec(`UPDATE session_message SET data=json_set(data,'$.tokens.output',6,'$.model.variant','low') WHERE id='a'`)
	check(3, "64")
	exec(`INSERT INTO event VALUES('e1','s',1,1704067200008,'session.usage.recorded.1','{"sessionID":"s","source":"compaction","tokens":{"input":5,"output":1,"reasoning":0,"cache":{"write":2,"read":2}}}')`)
	if s := check(3, "64"); len(s.OpenCodeDiagnostics) == 0 {
		t.Fatal("partial replacement missing diagnostic")
	}
	exec(`INSERT INTO event VALUES('e2','s',2,1704067200009,'session.usage.recorded.1','{"sessionID":"s","source":"compaction","tokens":{"input":5,"output":1,"reasoning":1,"cache":{"write":1,"read":2}}}')`)
	check(4, "64")
	exec(`DELETE FROM event; UPDATE session_message SET data='{}' WHERE id='a'`)
	check(4, "64")
	check(4, "64")
}

func TestOpenCodeCopyConflictAndRestart(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	a, b := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	updateRepairFixture(t, a, openCodeSQL)
	updateRepairFixture(t, b, openCodeSQL)
	opts := SummaryOptions{DataDir: filepath.Join(dir, "state"), SourcePlans: []SourcePlan{{Agent: model.OpenCode, Root: a}, {Agent: model.OpenCode, Root: b}}}
	check := func(conflict bool) {
		t.Helper()
		s := repairSummary(t, opts)
		if s.Totals.Requests != 3 || s.Totals.Tokens.Total().String() != "60" || conflict != (len(s.OpenCodeDiagnostics) > 0) {
			t.Fatalf("%+v %v", s.Totals, s.Warnings)
		}
	}
	check(false)
	updateRepairFixture(t, b, `UPDATE session_message SET time_updated=time_updated+50,data=json_set(data,'$.tokens.input',99) WHERE id='b'`)
	check(true)
	opts.SourcePlans = opts.SourcePlans[1:]
	check(true)
	updateRepairFixture(t, b, `DELETE FROM session_message;`)
	check(false)
}
