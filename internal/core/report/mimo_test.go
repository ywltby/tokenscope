package report

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/mimo"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func miMoExec(t *testing.T, path, sql string) {
	t.Helper()
	c, err := sqliteengine.OpenReadWrite(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ExecContext(t.Context(), sql)
	if err = errors.Join(err, c.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestMiMoModelDrillAndWorkspace(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(testutil.RecycledTempDir(t), "mimo.db")
	miMoFixture(t, p)
	miMoExec(t, p, `INSERT INTO message SELECT 'separator',session_id,agent_id,1007,json_set(data,'$.modelID','--.') FROM message WHERE id='b';
 INSERT INTO message SELECT 'real',session_id,agent_id,1008,json_set(data,'$.modelID','(unknown)') FROM message WHERE id='b';`)
	if err := os.WriteFile(filepath.Join(root, "pricing.toml"), []byte("[[model]]\nprefix='unknown'\ninput=1\noutput=2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	opts := SummaryOptions{DataDir: root, By: aggregate.ByModel, SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: p}}}
	view := func() SummaryReport {
		v, err := svc.Summary(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	first := view()
	if len(first.DataGroups()) != 5 || first.Totals.Requests != 5 || first.Totals.Tokens.Total().String() != "90" {
		t.Fatal(first)
	}
	for _, g := range first.DataGroups() {
		page, err := svc.QueryEvents(t.Context(), first.QueryID, query.EventFilter{Model: &g.Key})
		if err != nil || page.Total != 1 || len(page.Rows) != 1 {
			t.Fatal(page, err, g)
		}
		r := page.Rows[0]
		if r.ModelMissing != (r.RecordID == "d") || r.CWDEvidence != "direct" || r.ModelMissing && r.CostUSD != nil || r.RecordID == "b" && r.CostUSD == nil {
			t.Fatal(r)
		}
	}
	key := "C:/work"
	page, err := svc.QueryEvents(t.Context(), first.QueryID, query.EventFilter{Project: &key})
	if err != nil || page.Total != 2 || *page.Rows[0].EventCWD != "C:/work/lib" {
		t.Fatal(page, err)
	}
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.modelID','unknown') WHERE id='d'`)
	next := view()
	if len(next.DataGroups()) != 4 {
		t.Fatal(next)
	}
	old, err := svc.QuerySummary(t.Context(), first.QueryID)
	if err != nil || len(old.DataGroups()) != 5 {
		t.Fatal(old, err)
	}
}

func TestMiMoLiteralModelsStaySeparateFromOtherAppsPlaceholders(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	m, z, c := filepath.Join(root, "mimo.db"), filepath.Join(root, "zcode.db"), filepath.Join(root, "codex")
	miMoFixture(t, m)
	miMoExec(t, m, `UPDATE message SET data=json_set(data,'$.modelID','(unknown)') WHERE id='a';
 INSERT INTO message SELECT 'raw',session_id,agent_id,1008,json_set(data,'$.modelID','mimo:missing-model') FROM message WHERE id='b'`)
	updateRepairFixture(t, z, zcodeRepairDDL+`INSERT INTO model_usage VALUES('z','s','-',1700000000123,'completed',100,0,0,0)`)
	if err := os.Mkdir(c, 0700); err != nil {
		t.Fatal(err)
	}
	const codex = `{"timestamp":"2026-07-17T15:50:00Z","type":"session_meta","payload":{"id":"cx","cwd":"C:/work"}}
{"timestamp":"2026-07-17T15:58:00Z","type":"turn_context","payload":{"model":"-._","cwd":"C:/work"}}
{"timestamp":"2026-07-17T15:59:00Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":10,"total_tokens":20}}}}
`
	if err := os.WriteFile(filepath.Join(c, "rollout-missing.jsonl"), []byte(codex), 0600); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	view, err := svc.Summary(t.Context(), SummaryOptions{DataDir: filepath.Join(root, "data"), By: aggregate.ByModel,
		SourcePlans: []SourcePlan{{Agent: model.Codex, Root: c}, {Agent: model.ZCode, Root: z}, {Agent: model.MiMo, Root: m}}})
	if err != nil {
		t.Fatal(err)
	}
	if view.Totals.Requests != 6 || len(view.DataGroups()) != 6 {
		t.Fatalf("literal model grouped with placeholder: %d requests in %d groups", view.Totals.Requests, len(view.DataGroups()))
	}
	for _, g := range view.DataGroups() {
		page, err := svc.QueryEvents(t.Context(), view.QueryID, query.EventFilter{Model: &g.Key})
		if err != nil || page.Total != 1 || len(page.Rows) != 1 {
			t.Fatalf("filter %q returned %d requests: %v", g.Key, page.Total, err)
		}
		if row := page.Rows[0]; row.Agent == model.MiMo && !row.ModelMissing && (g.Label == nil || *g.Label != row.Model) {
			t.Errorf("lost literal model label %q", row.Model)
		}
	}
}

func miMoFixture(t *testing.T, p string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata", "fixtures", "mimo", "ledger.sql"))
	if err != nil {
		t.Fatal(err)
	}
	miMoExec(t, p, string(data))
}

func miMoRows(t *testing.T, db *history.DB) map[string]history.Row {
	t.Helper()
	s, err := db.ReadSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows := map[string]history.Row{}
	err = s.ForEachRowBatchWindow(t.Context(), history.RowWindow{}, 2, func(batch []history.Row) error {
		for _, r := range batch {
			if _, ok := rows[*r.RecordID]; ok {
				t.Fatal("duplicate")
			}
			rows[*r.RecordID] = r
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestMiMoCollectionReplayAndLateImport(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p, copyDB := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
	miMoFixture(t, p)
	miMoFixture(t, copyDB)
	path := filepath.Join(root, "history.db")
	open := func() *history.DB {
		db, err := history.Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	defer func() { db.Close() }()
	opts := SummaryOptions{SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: p}}}
	scan := func(changed bool) map[string]history.Row {
		t.Helper()
		result, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now())
		if err != nil || result.Changed != changed {
			t.Fatalf("expected changed=%v, result=%+v err=%v", changed, result, err)
		}
		return miMoRows(t, db)
	}
	rows := scan(true)
	if len(rows) != 3 || rows["a"].OutputTokens != "23" || rows["d"].ModelMissing != 1 || rows["b"].ModelMissing != 0 || rows["a"].CwdEvidence != "direct" {
		t.Fatal(rows)
	}
	scan(false)
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.tokens.output',1) WHERE id='b'`)
	if r := scan(true)["b"]; r.OutputTokens != "1" || r.ID != rows["b"].ID {
		t.Fatal(r)
	}
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','C:/work/new','$.modelID','new') WHERE id='d'`)
	if r := scan(true)["d"]; r.ModelMissing != 0 || r.ModelRaw != "new" || *r.EventCwd != "C:/work/new" || *r.ProjectKey != "C:/work" {
		t.Fatal(r)
	}
	miMoExec(t, p, `UPDATE message SET data='{' WHERE id='b'`)
	if r := scan(false)["b"]; r.OutputTokens != "1" {
		t.Fatal(r)
	}
	opts.SourcePlans = append(opts.SourcePlans, SourcePlan{Agent: model.MiMo, Root: copyDB})
	miMoExec(t, p, `INSERT INTO external_import VALUES('codex','s','["a"]')`)
	if r := scan(true); len(r) != 2 || r["b"].OutputTokens != "1" {
		t.Fatal(r)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	opts.SourcePlans = opts.SourcePlans[1:]
	if r := scan(false); len(r) != 2 || r["d"].ModelRaw != "new" {
		t.Fatal(r)
	}
}

func TestMiMoFirstOwnerManualWins(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	a, b := filepath.Join(root, "a.db"), filepath.Join(root, "z.db")
	miMoFixture(t, a)
	miMoFixture(t, b)
	miMoExec(t, b, `UPDATE message SET data=json_set(data,'$.tokens.output',4) WHERE id='b'`)
	db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := settings.DefaultSourceConfig()
	cfg.AdditionalPaths = []settings.AdditionalSourcePath{{Path: b, Enabled: true}}
	opts := SummaryOptions{Settings: settings.Settings{Sources: settings.AgentSources{MiMo: &cfg}}, Discovery: &discovery.Context{DefaultRoots: map[model.AgentKind][]string{model.MiMo: {a}}}}
	result, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now())
	if err != nil || len(result.Warnings) == 0 {
		t.Fatalf("%+v %v", result, err)
	}
	if r := miMoRows(t, db); len(r) != 3 || r["b"].OutputTokens != "4" {
		t.Fatal(r)
	}
}

func TestMiMoDoesNotDowngradeProofOrRetractUnrelatedOwner(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	a, b := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
	miMoFixture(t, a)
	miMoFixture(t, b)
	db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scan := func(path string) *CollectionSnapshot {
		t.Helper()
		opts := SummaryOptions{SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: path}}}
		result, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	scan(a)
	miMoExec(t, a, `DELETE FROM part WHERE id='p1'; UPDATE message SET data=json_set(data,'$.tokens.input',1,'$.tokens.total',69) WHERE id='a'`)
	if scan(a).Changed || miMoRows(t, db)["a"].InputTokens != "10" {
		t.Fatal("lost step overwrote verified usage")
	}
	miMoExec(t, b, `UPDATE message SET data=json_set(data,'$.modelID','other-model') WHERE id='a';INSERT INTO external_import VALUES('cc','s','["a"]')`)
	if scan(b).Changed || miMoRows(t, db)["a"].InputTokens != "10" {
		t.Fatal("unrelated import retracted the owner")
	}
	miMoExec(t, a, `INSERT INTO part VALUES ('step','s','a','{"type":"step-finish","tokens":{"input":1,"output":20,"reasoning":3,"cache":{"read":40,"write":5}}}')`)
	if !scan(a).Changed || miMoRows(t, db)["a"].InputTokens != "1" {
		t.Fatal("repaired step not accepted")
	}
	miMoExec(t, a, `UPDATE message SET data=json_set(data,'$.tokens.input',10,'$.tokens.total',78) WHERE id='a'`)
	one, two := scan(a), scan(a)
	if one.Changed || two.Changed || len(two.Warnings) <= len(one.Warnings) || miMoRows(t, db)["a"].InputTokens != "1" {
		t.Fatal(one, two)
	}
}

func TestMiMoLateImportAfterMessagePrunedStillBlocksProvenCopy(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p, other := filepath.Join(root, "a.db"), filepath.Join(root, "copy.db")
	miMoFixture(t, p)
	miMoFixture(t, other)
	db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scan := func(path string) int {
		t.Helper()
		opts := SummaryOptions{SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: path}}}
		if _, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now()); err != nil {
			t.Fatal(err)
		}
		return len(miMoRows(t, db))
	}
	if scan(p) != 3 {
		t.Fatal("initial event missing")
	}
	miMoExec(t, p, `DELETE FROM message WHERE id='a'; DELETE FROM part WHERE message_id='a'; INSERT INTO external_import VALUES ('cc','s','["a"]')`)
	if scan(p) != 2 || scan(p) != 2 || scan(other) != 2 {
		t.Fatal("a proven copy of an imported request reappeared")
	}
}

func TestMiMoRoundBudgetNeverRegistersPartialSuccess(t *testing.T) {
	p := filepath.Join(testutil.RecycledTempDir(t), "test.db")
	miMoFixture(t, p)
	for _, unit := range []string{"events", "bytes"} {
		var out CollectionSnapshot
		var round miMoRound
		row := discovery.ResolvedRoot{App: model.MiMo}
		key := history.SourceFileKey{App: model.MiMo, Root: p, Path: p}
		read := func() {
			round.capture(t.Context(), row, key, p, "", &out)
			round.project(time.Now(), &out)
		}
		read()
		if len(round.staged) != 1 {
			t.Fatal("seed was not staged")
		}
		out = CollectionSnapshot{}
		if unit == "events" {
			round.count = mimo.MaxRoundEvents - 3
		} else {
			round.bytes = mimo.MaxRoundBytes - round.bytes + 1
		}
		read()
		events, files := round.finish(nil, true, nil, nil)
		if len(events) != 0 || len(files) != 0 || !out.RetryRequired || len(out.mimoFaults) != 1 {
			t.Fatal(round, out)
		}
		f := out.mimoFaults[0]
		limit := uint64(mimo.MaxRoundEvents)
		if unit == "bytes" {
			limit = uint64(mimo.MaxRoundBytes)
		}
		if f.Kind != FaultMiMoLimit || f.Unit != unit || f.Actual != limit+1 || f.Limit != limit {
			t.Fatalf("missing round usage and budget: %+v", f)
		}
	}
}

// Reopen TokenScope at each boundary while the source writer stays open.
// The source main file does not change until the final checkpoint.
func TestMiMoWALAcrossRestartsCorrectionsAndMidnight(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "ledger.db")
	miMoFixture(t, p)
	db, err := sqliteengine.OpenReadWrite(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	update := func(sql string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	zone := "Asia/Shanghai"
	day := time.Date(2026, 11, 5, 16, 0, 0, 0, time.UTC).UnixMilli()
	update(fmt.Sprintf(`PRAGMA wal_autocheckpoint=0;
		DELETE FROM part; DELETE FROM external_import; DELETE FROM message WHERE id NOT IN ('c','u');
		ALTER TABLE message ADD COLUMN time_updated INTEGER;
		UPDATE message SET data=json_set(data,'$.parentID','u','$.modelID','m','$.path.cwd','C:/work/sub'), time_created=%d,time_updated=%d WHERE id='c';`, day-1, day))
	cfg := settings.DefaultSourceConfig()
	opts := SummaryOptions{DataDir: filepath.Join(root, "state"), By: aggregate.ByDay, Timezone: &zone,
		Settings:    settings.Settings{Sources: settings.AgentSources{MiMo: &cfg}},
		SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: p}}}
	check := func(want uint64, n int, days int) SummaryReport {
		t.Helper()
		svc := NewService(ServiceConfig{})
		defer svc.Close()
		got, err := svc.Summary(t.Context(), opts)
		if err != nil || got.Totals.Tokens.Total().String() != fmt.Sprint(want) || got.Totals.Requests != uint64(n) || len(got.DataGroups()) != days {
			t.Fatalf("want %d from %d requests in %d days; got %+v, %v %v", want, n, days, got.Totals, got.DataGroups(), err)
		}
		return got
	}
	check(0, 0, 0)
	update(`INSERT INTO part VALUES ('finish','s','c','{"type":"step-finish","tokens":{"input":100,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}}')`)
	check(0, 0, 0)
	check(0, 0, 0)
	update(`UPDATE message SET data=json_set(data,'$.tokens.input',100) WHERE id='c'`)
	check(100, 1, 1)
	update(`UPDATE message SET data=json_set(data,'$.time.completed',2000) WHERE id='c'`)
	check(100, 1, 1)
	update(`INSERT INTO part SELECT 'other', session_id,message_id,data FROM part WHERE id='finish'`)
	check(100, 1, 1)
	update(fmt.Sprintf(`DELETE FROM part WHERE id='other';
		INSERT INTO message SELECT 'retry',session_id,agent_id,%d,json_set(data,'$.tokens.input',30),time_updated FROM message WHERE id='c';
		INSERT INTO part SELECT 'retry-step',session_id,'retry',json_set(data,'$.tokens.input',30) FROM part WHERE id='finish'`, day))
	check(130, 2, 2)
	update(`UPDATE message SET data=json_set(data,'$.tokens.input',90) WHERE id='c'; UPDATE part SET data=json_set(data,'$.tokens.input',90) WHERE id='finish'`)
	check(120, 2, 2)
	update(`UPDATE message SET time_updated=time_updated-1, data=json_set(data,'$.tokens.input',100) WHERE id='c'; UPDATE part SET data=json_set(data,'$.tokens.input',100) WHERE id='finish'`)
	if r := check(120, 2, 2); len(r.MiMoDiagnostics) == 0 {
		t.Fatal("source rollback was not reported")
	}
	update(`UPDATE message SET time_updated=time_updated+1, data=json_set(data,'$.tokens.input',90) WHERE id='c'; UPDATE part SET data=json_set(data,'$.tokens.input',90) WHERE id='finish'; PRAGMA wal_checkpoint(TRUNCATE)`)
	if r := check(120, 2, 2); len(r.MiMoDiagnostics) != 0 {
		t.Fatal(r.MiMoDiagnostics)
	}
	cfg.Enabled = false
	check(120, 2, 2)
	cfg.Enabled = true
	opts.SourcePlans = append(opts.SourcePlans, opts.SourcePlans[0])
	check(120, 2, 2)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	offline := filepath.Join(root, "offline.db")
	if err := os.Rename(p, offline); err != nil {
		t.Fatal(err)
	}
	check(120, 2, 2)
	if err := os.Rename(offline, p); err != nil {
		t.Fatal(err)
	}
	check(120, 2, 2)
}

func TestMiMoImportProofFromPrunedMirrorIsBackedUpBeforeRemoval(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	a, b := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
	miMoFixture(t, a)
	miMoFixture(t, b)
	db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scan := func(paths ...string) int {
		t.Helper()
		var opts SummaryOptions
		for _, p := range paths {
			opts.SourcePlans = append(opts.SourcePlans, SourcePlan{Agent: model.MiMo, Root: p})
		}
		if _, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now()); err != nil {
			t.Fatal(err)
		}
		return len(miMoRows(t, db))
	}
	if scan(b, a) != 3 {
		t.Fatal("mirror counted twice")
	}
	miMoExec(t, b, `DELETE FROM message WHERE id='a';DELETE FROM part WHERE message_id='a';INSERT INTO external_import VALUES('opencode','s','["a"]')`)
	if scan(b) != 2 || scan(a) != 2 {
		t.Fatal("proven imported mirror reactivated")
	}
}

func TestMiMoReplacementCannotInheritOwnerWithSameSizeAndTime(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p, moved := filepath.Join(root, "same.db"), filepath.Join(root, "moved.db")
	miMoFixture(t, p)
	db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scan := func(path string) *CollectionSnapshot {
		t.Helper()
		opts := SummaryOptions{SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: path}}}
		result, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	scan(p)
	if err := os.Rename(p, moved); err != nil {
		t.Fatal(err)
	}
	// Windows may load the identity lazily when SameFile is called.
	before, err := os.Stat(moved)
	if err != nil {
		t.Fatal(err)
	}
	miMoFixture(t, p)
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.tokens.output',4) WHERE id='b'`)
	if err := os.Chtimes(p, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(p)
	if err != nil || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || os.SameFile(before, after) {
		t.Fatal("invalid replacement fixture", err)
	}
	if r := scan(p); r.Changed || len(r.Warnings) == 0 || miMoRows(t, db)["b"].OutputTokens != "2" {
		t.Fatal("same-path replacement adopted owner", r)
	}
	miMoExec(t, moved, `UPDATE message SET data=json_set(data,'$.tokens.output',1) WHERE id='b'`)
	if !scan(moved).Changed || miMoRows(t, db)["b"].OutputTokens != "1" {
		t.Fatal("renamed owner could not correct usage")
	}
}

func TestMiMoProjectsUseSameRootsAsClaudeAndCodex(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "mimo.db")
	miMoFixture(t, p)
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/work') WHERE id='b'`)
	writeLog := func(dir, file, data string) string {
		t.Helper()
		path := filepath.Join(root, dir)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, file), []byte(data+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	claude := writeLog("claude", "work.jsonl", `{"type":"assistant","sessionId":"cc","cwd":"C:/work","timestamp":"2026-07-17T15:59:00Z","message":{"id":"m","model":"synthetic","usage":{"input_tokens":30}}}`)
	codex := writeLog("codex", "rollout-work.jsonl", `{"timestamp":"2026-07-17T15:50:00Z","type":"session_meta","payload":{"id":"cx","cwd":"C:/work"}}
{"timestamp":"2026-07-17T15:58:00Z","type":"turn_context","payload":{"turn_id":"t1","model":"synthetic","cwd":"C:/work/sub"}}
{"timestamp":"2026-07-17T15:59:00Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":10,"total_tokens":20}}}}`)
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	view, err := svc.Summary(t.Context(), SummaryOptions{DataDir: filepath.Join(root, "state"), By: aggregate.ByProject,
		SourcePlans: []SourcePlan{{Agent: model.ClaudeCode, Root: claude}, {Agent: model.Codex, Root: codex}, {Agent: model.MiMo, Root: p}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.DataGroups()) != 2 || view.Totals.Requests != 5 || view.Totals.Tokens.Total().String() != "134" {
		t.Fatal(view.DataGroups(), view.Totals)
	}
	for project, want := range map[string]map[model.AgentKind]int{
		"C:/work": {model.MiMo: 2, model.ClaudeCode: 1, model.Codex: 1},
		"D:/work": {model.MiMo: 1},
	} {
		page, err := svc.QueryEvents(t.Context(), view.QueryID, query.EventFilter{Project: &project})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Rows {
			want[row.Agent]--
		}
		for agent, diff := range want {
			if diff != 0 {
				t.Fatalf("project %s, %s request delta %d", project, agent, diff)
			}
		}
	}
}

func TestMiMoMissingStepStillAllowsModelRepairOnly(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "mimo.db")
	miMoFixture(t, p)
	miMoExec(t, p, `UPDATE message SET data=json_remove(data,'$.modelID') WHERE id='a'`)
	db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scan := func() history.Row {
		t.Helper()
		opts := SummaryOptions{SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: p}}}
		if _, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now()); err != nil {
			t.Fatal(err)
		}
		return miMoRows(t, db)["a"]
	}
	old := scan()
	if old.ModelMissing != 1 {
		t.Fatal(old)
	}
	miMoExec(t, p, `DELETE FROM part WHERE id='p1';
		UPDATE message SET data=json_set(data,'$.modelID','new-id') WHERE id='a'`)
	if r := scan(); r.ID != old.ID || r.ModelMissing != 0 || r.ModelRaw != "new-id" || r.OutputTokens != "23" {
		t.Fatal("verified counts prevented model repair", r)
	}
	// Equal combined output is insufficient to validate a change to the
	// original output/reasoning split when its corroborating step is gone.
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.modelID','other','$.tokens.output',21,'$.tokens.reasoning',2) WHERE id='a'`)
	if r := scan(); r.ID != old.ID || r.ModelRaw != "new-id" {
		t.Fatal("unverified usage change replaced a verified observation", r)
	}
}

func TestMiMoInvalidUsageDiagnostics(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "bad.db")
	miMoFixture(t, p)
	miMoExec(t, p, `INSERT INTO message SELECT 'missing',session_id,'main',1011,json_remove(data,'$.tokens.output') FROM message WHERE id='b';
 INSERT INTO message SELECT 'negative',session_id,'main',1012,json_set(data,'$.tokens.input',-1) FROM message WHERE id='b';
 INSERT INTO message SELECT 'decimal',session_id,'main',1013,json_set(data,'$.tokens.output',1.5) FROM message WHERE id='b';
 INSERT INTO message SELECT 'overflow',session_id,'main',1014,replace(data,'"input":1','"input":18446744073709551615') FROM message WHERE id='b';
 INSERT INTO message SELECT 'total',session_id,'main',1015,json_set(data,'$.tokens.total',999) FROM message WHERE id='b';`)
	svc := NewService(ServiceConfig{})
	defer svc.Close()
	view, err := svc.Summary(t.Context(), SummaryOptions{DataDir: filepath.Join(root, "state"),
		SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: p}}})
	if err != nil || view.Totals.Requests != 3 || view.Totals.Tokens.Total().String() != "84" {
		t.Fatal(view.Totals, err)
	}
	want := map[SourceFaultKind]uint64{"mimo_usage_missing": 1, "mimo_usage_negative": 1, "mimo_usage_invalid": 1, "mimo_usage_overflow": 1, "mimo_usage_total": 1}
	for _, f := range view.MiMoDiagnostics {
		if want[f.Kind] == f.Actual {
			delete(want, f.Kind)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing token anomaly counts: %v", want)
	}
}

func TestMiMoWorkspaceReplayAfterLateDirectoryAndImport(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "mimo.db")
	miMoFixture(t, p)
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo/sub') WHERE id='d'`)
	db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rowID int64
	check := func(project string, n int) {
		t.Helper()
		opts := SummaryOptions{SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: p}}}
		if _, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now()); err != nil {
			t.Fatal(err)
		}
		rows := miMoRows(t, db)
		r := rows["d"]
		if rowID == 0 {
			rowID = r.ID
		}
		if len(rows) != n || r.ID != rowID || r.ProjectKey == nil || *r.ProjectKey != project || r.EventCwd == nil ||
			*r.EventCwd != "D:/repo/sub" || r.CwdEvidence != "direct" || r.OutputTokens != "2" {
			t.Fatalf("want %s in %d requests, got %d, %+v", project, n, len(rows), r)
		}
	}
	check("D:/repo/sub", 3)
	// Same timestamp as d. Its lower ID must determine the order, even
	// though this root observation arrives later in the source database.
	miMoExec(t, p, `INSERT INTO message SELECT 'cc', session_id,agent_id,time_created,
 json_set(data,'$.path.cwd','D:/repo') FROM message WHERE id='d'`)
	check("D:/repo", 4)
	miMoExec(t, p, `INSERT INTO external_import VALUES('opencode','s','["cc"]')`)
	check("D:/repo/sub", 3)
	check("D:/repo/sub", 3)
}

func TestMiMoPathOnlyIdentityCannotAuthorizeCorrection(t *testing.T) {
	db, err := history.Open(t.Context(), filepath.Join(testutil.RecycledTempDir(t), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	event := model.UsageEvent{Agent: model.MiMo, SessionID: "s", RecordID: "r", SourcePath: "C:/demo.db", MiMoSource: "path:c:/demo.db",
		Model: "m", TS: time.Unix(100, 0), Project: model.UnknownProject, CWDEvidence: "unknown", InputTokens: 100, MiMoSignature: "first", MiMoUsageSignature: "100"}
	write := func() history.WriteSummary {
		t.Helper()
		out, err := db.WriteCollectedWithRegistrations(t.Context(), []history.EventWrite{nativeWrite(event)}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if w := write(); w.Inserted != 1 {
		t.Fatal(w)
	}
	event.InputTokens, event.MiMoSignature, event.MiMoUsageSignature = 90, "second", "90"
	if w := write(); w.Conflicts != 1 || miMoRows(t, db)["r"].InputTokens != "100" {
		t.Fatal(w)
	}
	event.RecordID = "independent"
	if w := write(); w.Inserted != 1 || len(miMoRows(t, db)) != 2 {
		t.Fatal(w)
	}
}

func TestMiMoPreviousDirectorySurvivesPruningUntilImportIsProven(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "mimo.db")
	miMoFixture(t, p)
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/other') WHERE id='a';
 UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='d'`)
	check := func(project, evidence string) history.Row {
		t.Helper()
		db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		opts := SummaryOptions{SourcePlans: []SourcePlan{{Agent: model.MiMo, Root: p}}}
		if _, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now()); err != nil {
			t.Fatal(err)
		}
		got := miMoRows(t, db)["d"]
		if got.ProjectKey == nil || *got.ProjectKey != project || got.EventCwd == nil || *got.EventCwd != project || got.CwdEvidence != evidence {
			t.Fatalf("want %s %s, got %+v", project, evidence, got)
		}
		return got
	}
	check("D:/other", "previous")
	miMoExec(t, p, `DELETE FROM message WHERE id='a'; DELETE FROM part WHERE message_id='a';
 UPDATE message SET data=json_set(data,'$.modelID','repaired') WHERE id='d'`)
	if r := check("D:/other", "previous"); r.ModelRaw != "repaired" {
		t.Fatal(r)
	}
	// An earlier row at the same millisecond comes before the lost 'a'.
	miMoExec(t, p, `INSERT INTO message SELECT '0', session_id, agent_id, 1002, json_set(data,'$.path.cwd','E:/earlier') FROM message WHERE id='c'`)
	check("D:/other", "previous")
	// Import evidence for an unrelated record must not change d's workspace.
	miMoExec(t, p, `INSERT INTO external_import VALUES('cc','s','["b"]')`)
	check("D:/other", "previous")
	miMoExec(t, p, `INSERT INTO external_import VALUES('cc','s','["a"]')`)
	check("E:/earlier", "previous")
	miMoExec(t, p, `INSERT INTO external_import VALUES('cc','s','["0"]')`)
	check("C:/work", "inherited")
}

func miMoReopenAndScan(t *testing.T, root string, paths ...string) map[string]history.Row {
	t.Helper()
	db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var opts SummaryOptions
	for _, p := range paths {
		opts.SourcePlans = append(opts.SourcePlans, SourcePlan{Agent: model.MiMo, Root: p})
	}
	if _, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	return miMoRows(t, db)
}

func miMoPath(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestMiMoPruningPreservesProjectRootAndParentWorkspace(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "mimo.db")
	miMoFixture(t, p)
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo') WHERE id='a';
 INSERT INTO actor_registry VALUES ('s','worker','main',1003);
 UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='b';
 UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo/src') WHERE id='d';
 INSERT INTO message SELECT 'e',session_id,agent_id,1006,json_remove(data,'$.path.cwd') FROM message WHERE id='d'`)
	check := func(rows map[string]history.Row, id, project, cwd, evidence string) {
		t.Helper()
		row := rows[id]
		if miMoPath(row.ProjectKey) != project || miMoPath(row.EventCwd) != cwd || row.CwdEvidence != evidence {
			t.Errorf("%s: want project=%s cwd=%s source=%s, got project=%s cwd=%s source=%s", id, project, cwd, evidence, miMoPath(row.ProjectKey), miMoPath(row.EventCwd), row.CwdEvidence)
		}
	}
	for i := 0; i < 3; i++ {
		if i == 1 {
			miMoExec(t, p, `DELETE FROM message WHERE id='a'; DELETE FROM part WHERE message_id='a';
 UPDATE message SET data=json_set(data,'$.modelID','repaired') WHERE id='d'`)
		}
		rows := miMoReopenAndScan(t, root, p)
		check(rows, "b", "D:/repo", "D:/repo", "inherited")
		check(rows, "d", "D:/repo", "D:/repo/src", "direct")
		check(rows, "e", "D:/repo", "D:/repo/src", "previous")
		if i > 0 && rows["d"].ModelRaw != "repaired" {
			t.Fatal("preserving project must not block model corrections")
		}
	}
	miMoExec(t, p, `INSERT INTO external_import VALUES('cc','s','["a"]')`)
	rows := miMoReopenAndScan(t, root, p)
	check(rows, "b", "C:/work", "C:/work", "inherited")
	check(rows, "d", "D:/repo/src", "D:/repo/src", "direct")
	check(rows, "e", "D:/repo/src", "D:/repo/src", "previous")
}

func TestMiMoSessionDirectorySurvivesPruningOnlyForItsDatabase(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "mimo.db")
	miMoFixture(t, p)
	check := func(rows map[string]history.Row, id, project, cwd, initial string) {
		t.Helper()
		row := rows[id]
		if miMoPath(row.ProjectKey) != project || miMoPath(row.EventCwd) != cwd || miMoPath(row.SessionInitialCwd) != initial || row.CwdEvidence != "direct" {
			t.Errorf("%s: want root=%s cwd=%s initial=%s, got root=%s cwd=%s initial=%s source=%s", id, project, cwd, initial,
				miMoPath(row.ProjectKey), miMoPath(row.EventCwd), miMoPath(row.SessionInitialCwd), row.CwdEvidence)
		}
	}
	before := miMoReopenAndScan(t, root, p)
	check(before, "a", "C:/work", "C:/work/src", "C:/work")
	check(before, "d", "C:/work", "C:/work/lib", "C:/work")
	miMoExec(t, p, `DELETE FROM session;
 UPDATE message SET data=json_set(data,'$.modelID','repaired') WHERE id='d';
 INSERT INTO message SELECT 'new',session_id,agent_id,1010,json_set(data,'$.path.cwd','C:/work/docs') FROM message WHERE id='d'`)
	for range 2 {
		rows := miMoReopenAndScan(t, root, p)
		check(rows, "a", "C:/work", "C:/work/src", "C:/work")
		check(rows, "b", "D:/tools", "D:/tools", "C:/work")
		check(rows, "d", "C:/work", "C:/work/lib", "C:/work")
		check(rows, "new", "C:/work", "C:/work/docs", "C:/work")
		if len(rows) != 4 || rows["d"].ID != before["d"].ID || rows["d"].ModelRaw != "repaired" {
			t.Fatal("directory recovery changed identity or blocked a model repair")
		}
	}
	// A genuine switch outside the former root resets it, even with no session row.
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/outside') WHERE id='c'`)
	rows := miMoReopenAndScan(t, root, p)
	check(rows, "a", "C:/work", "C:/work/src", "C:/work")
	check(rows, "d", "C:/work/lib", "C:/work/lib", "C:/work")
	// A new valid session directory takes precedence over the saved one.
	miMoExec(t, p, `INSERT INTO session VALUES('s','C:/',1000); DELETE FROM message WHERE id='c'`)
	check(miMoReopenAndScan(t, root, p), "d", "C:/", "C:/work/lib", "C:/")
	miMoExec(t, p, `UPDATE session SET directory='../invalid'`)
	check(miMoReopenAndScan(t, root, p), "d", "C:/", "C:/work/lib", "C:/")
	q := filepath.Join(root, "independent.db")
	miMoFixture(t, q)
	miMoExec(t, q, `DELETE FROM session; DELETE FROM part; DELETE FROM external_import;
 DELETE FROM message WHERE id <> 'd'; UPDATE message SET id='independent'`)
	check(miMoReopenAndScan(t, root, q), "independent", "C:/work/lib", "C:/work/lib", "C:/work/lib")
}

func TestMiMoConfirmedImportsDoNotSupplyNativeWorkspace(t *testing.T) {
	for _, mode := range []string{"ledger-pruned", "later-mirror", "first-scan-mirror"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			a, b := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
			for _, p := range []string{a, b} {
				miMoFixture(t, p)
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/imported') WHERE id='a';
 UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='d'`)
			}
			scan := func(paths ...string) map[string]history.Row {
				t.Helper()
				db, err := history.Open(t.Context(), filepath.Join(root, "history.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				var opts SummaryOptions
				for _, p := range paths {
					opts.SourcePlans = append(opts.SourcePlans, SourcePlan{Agent: model.MiMo, Root: p})
				}
				if _, err := collectSources(t.Context(), db, opts, pricing.LoadOutcome{}, time.Now()); err != nil {
					t.Fatal(err)
				}
				return miMoRows(t, db)
			}
			check := func(rows map[string]history.Row) {
				t.Helper()
				d := rows["d"]
				if len(rows) != 2 || miMoPath(d.ProjectKey) != "C:/work" || miMoPath(d.EventCwd) != "C:/work" || d.CwdEvidence != "inherited" {
					t.Errorf("want 2 native requests, d inherited C:/work, got %d project=%s cwd=%s evidence=%s",
						len(rows), miMoPath(d.ProjectKey), miMoPath(d.EventCwd), d.CwdEvidence)
				}
			}
			const mark = `INSERT INTO external_import VALUES('cc','s','["a"]')`
			if mode == "ledger-pruned" {
				miMoExec(t, a, mark)
				check(scan(a))
				miMoExec(t, a, `DELETE FROM external_import`)
			} else {
				if mode == "later-mirror" {
					if r := scan(a); len(r) != 3 || miMoPath(r["d"].ProjectKey) != "D:/imported" {
						t.Fatal("expected the original directory before import proof")
					}
				}
				miMoExec(t, b, mark)
				check(scan(a, b))
			}
			check(scan(a))
			check(scan(a))
		})
	}
}

func TestMiMoPrunedSwitchStillGroupsNewSiblings(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "mimo.db")
	miMoFixture(t, p)
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo') WHERE id='a';
 UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo/src') WHERE id='d'`)
	check := func(rows map[string]history.Row, id, project, cwd string) {
		t.Helper()
		row := rows[id]
		if miMoPath(row.ProjectKey) != project || miMoPath(row.EventCwd) != cwd {
			t.Errorf("%s: want project=%s cwd=%s, got project=%s cwd=%s", id, project, cwd, miMoPath(row.ProjectKey), miMoPath(row.EventCwd))
		}
	}
	check(miMoReopenAndScan(t, root, p), "d", "D:/repo", "D:/repo/src")
	miMoExec(t, p, `DELETE FROM message WHERE id='a'; DELETE FROM part WHERE message_id='a';
 INSERT INTO message SELECT 'later',session_id,agent_id,1010,json_set(data,'$.path.cwd','D:/repo/lib') FROM message WHERE id='d';
 INSERT INTO message SELECT 'after',session_id,agent_id,1011,json_remove(data,'$.path.cwd') FROM message WHERE id='d';
 INSERT INTO actor_registry VALUES ('s','child','main',1012);
 INSERT INTO message SELECT 'child',session_id,'child',1013,json_remove(data,'$.path.cwd') FROM message WHERE id='d'`)
	for range 2 {
		rows := miMoReopenAndScan(t, root, p)
		check(rows, "d", "D:/repo", "D:/repo/src")
		for _, id := range []string{"later", "after", "child"} {
			check(rows, id, "D:/repo", "D:/repo/lib")
		}
	}
	// A newly seen switch between the old subdirectory and its sibling
	// ends the root, even if it contributed no tokens itself.
	miMoExec(t, p, `INSERT INTO message SELECT 'switch',session_id,agent_id,1009,json_set(data,'$.path.cwd','E:/other') FROM message WHERE id='c'`)
	rows := miMoReopenAndScan(t, root, p)
	check(rows, "d", "D:/repo", "D:/repo/src")
	for _, id := range []string{"later", "after", "child"} {
		check(rows, id, "D:/repo/lib", "D:/repo/lib")
	}
	miMoExec(t, p, `DELETE FROM message WHERE id='switch'; INSERT INTO external_import VALUES('cc','s','["a"]')`)
	rows = miMoReopenAndScan(t, root, p)
	check(rows, "d", "D:/repo/src", "D:/repo/src")
	check(rows, "later", "D:/repo/lib", "D:/repo/lib")
}

func TestMiMoPrunedWorkspacesRespectAgentFileAndImport(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "mimo.db")
	miMoFixture(t, p)
	miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo') WHERE id='a';
 DELETE FROM message WHERE id='d'`)
	if n := len(miMoReopenAndScan(t, root, p)); n != 2 {
		t.Fatalf("expected two native requests, got %d", n)
	}
	// No surviving main-agent message can supply the parent's directory.
	miMoExec(t, p, `DELETE FROM message WHERE id IN ('a','b','c'); DELETE FROM part;
 INSERT INTO actor_registry VALUES ('s','child','main',1003);
 INSERT INTO message SELECT 'child',session_id,'child',1010,data FROM message WHERE id='x';
 INSERT INTO message SELECT 'worker',session_id,'worker',1011,data FROM message WHERE id='x';
 INSERT INTO message SELECT 'independent',session_id,'other',1012,data FROM message WHERE id='x'`)
	check := func(rows map[string]history.Row, id, project string) {
		t.Helper()
		if got := miMoPath(rows[id].ProjectKey); got != project {
			t.Errorf("%s: want %s, got %s", id, project, got)
		}
	}
	rows := miMoReopenAndScan(t, root, p)
	check(rows, "child", "D:/repo")
	check(rows, "worker", "D:/tools")
	check(rows, "independent", "C:/work")
	if len(rows) != 5 {
		t.Fatalf("directory evidence changed usage: %d rows", len(rows))
	}
	q := filepath.Join(root, "other.db")
	miMoFixture(t, q)
	miMoExec(t, q, `DELETE FROM message WHERE id<>'x'; DELETE FROM part;
 UPDATE message SET id='unrelated',agent_id='worker',time_created=1015`)
	check(miMoReopenAndScan(t, root, q), "unrelated", "C:/work")
	miMoExec(t, p, `INSERT INTO external_import VALUES('cc','s','["a"]')`)
	rows = miMoReopenAndScan(t, root, p)
	check(rows, "child", "C:/work")
	check(rows, "worker", "D:/tools")
	if _, exists := rows["a"]; exists {
		t.Fatal("imported context survived as a native request")
	}
}

func TestMiMoPrunedWorkspacesPageAndRecheckMirror(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p, mirror := filepath.Join(root, "mimo.db"), filepath.Join(root, "mirror.db")
	for _, path := range []string{p, mirror} {
		miMoFixture(t, path)
		miMoExec(t, path, `DELETE FROM part;
 WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<257)
 INSERT INTO message SELECT printf('m%03d',n),session_id,agent_id,1000+n,
 json_set(data,'$.path.cwd',CASE WHEN n=257 THEN 'D:/late' ELSE 'C:/work/src' END)
 FROM seq, message WHERE id='d';
 DELETE FROM message WHERE id NOT LIKE 'm%'; DELETE FROM external_import`)
	}
	first := miMoReopenAndScan(t, root, p)
	if len(first) != 257 {
		t.Fatalf("want 257 observations, got %d", len(first))
	}
	miMoExec(t, p, `INSERT INTO message SELECT 'later', session_id, agent_id, 2000, json_remove(data,'$.path.cwd') FROM message WHERE id='m257';
 DELETE FROM message WHERE id<>'later'`)
	miMoExec(t, mirror, `DELETE FROM message WHERE id<>'m257'; INSERT INTO external_import VALUES('cc','s','["m257"]')`)
	rows := miMoReopenAndScan(t, root, p)
	later := rows["later"]
	if len(rows) != 258 || miMoPath(later.ProjectKey) != "D:/late" || later.CwdEvidence != "previous" {
		t.Fatalf("missing second page of directory evidence: %d %s %s", len(rows), miMoPath(later.ProjectKey), later.CwdEvidence)
	}
	for _, paths := range [][]string{{p, mirror}, {p}} {
		rows = miMoReopenAndScan(t, root, paths...)
		got := rows["later"]
		if len(rows) != 257 || got.ID != later.ID || miMoPath(got.ProjectKey) != "C:/work" || miMoPath(got.EventCwd) != "C:/work/src" {
			t.Errorf("retained imported directory: %d %s %s", len(rows), miMoPath(got.ProjectKey), miMoPath(got.EventCwd))
		}
	}
}
