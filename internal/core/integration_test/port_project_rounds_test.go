package integration_test

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/claude"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortProjectCWDContextLegacyCacheRoundTrip(t *testing.T) {
	ctx := t.Context()
	root := testutil.RecycledTempDir(t)
	old := filepath.Join(root, "old")
	src := filepath.Join(old, "source", "p.jsonl")
	portWrite(t, src, string(goldenRead(t, filepath.Join(goldenRepo(t), "testdata", "core-parity", "project-switch", "claude-switch.jsonl"))))
	parsed, err := claude.Parse(strings.NewReader(string(goldenRead(t, src))), src, filepath.Dir(src), nil)
	if err != nil || len(parsed.Events) != 5 {
		t.Fatalf("real parser did not reproduce pinned fixture: %+v %v", parsed, err)
	}
	path := filepath.Join(old, "cache.db")
	db, err := sqliteengine.OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, `CREATE TABLE files (id INTEGER PRIMARY KEY, agent TEXT, root TEXT, path TEXT, context_rev TEXT, size INTEGER, mtime_ms INTEGER);
CREATE TABLE events (file_id INTEGER, ts TEXT, record_id TEXT, model TEXT, session_id TEXT, project TEXT, session_initial_cwd TEXT, event_cwd TEXT,
line INTEGER, input INTEGER, output INTEGER, cache_write INTEGER, cache_read INTEGER);`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO files VALUES (1,'claude-code',?,?,'old',10,20)`, filepath.Dir(src), src); err != nil {
		t.Fatal(err)
	}
	for _, e := range parsed.Events {
		if _, err = db.ExecContext(ctx, `INSERT INTO events VALUES (1,?,?,?,?,?,?,?,?,?,?,?,?)`, e.TS.Format(time.RFC3339Nano), e.RecordID,
			e.Model, e.SessionID, e.Project, e.SessionInitialCWD, e.EventCWD, e.Line, e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := evidenceTree(t, old)
	o := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{})
	o.LegacyCachePath = path
	o.AsOf = time.Date(2026, 8, 7, 0, 0, 0, 0, time.UTC)
	for _, cycle := range []string{"migrate", "reopen"} {
		s := portService(t)
		h, err := s.QueryBegin(ctx, o, true)
		if err != nil {
			t.Fatal(err)
		}
		p, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{})
		s.Release(h.QueryID)
		if err != nil || p.Total != 5 || len(p.Rows) != 5 {
			t.Fatalf("%s cache-derived rows %+v %v", cycle, p, err)
		}
		byID := map[string]query.EventRow{}
		for _, r := range p.Rows {
			byID[r.RecordID] = r
		}
		for _, want := range parsed.Events {
			got := byID[want.RecordID]
			if got.Project != want.Project || !reflect.DeepEqual(got.SessionInitialCWD, want.SessionInitialCWD) || !reflect.DeepEqual(got.EventCWD, want.EventCWD) {
				t.Fatalf("%s project and original cwd evidence changed: %+v -> %+v", cycle, want, got)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if !sameHashes(before, evidenceTree(t, old)) {
		t.Fatal("legacy directory changed on read-only roundtrip")
	}
}

func TestPortProjectSwitchGroupsColdWarmRefreshAndDetailCosts(t *testing.T) {
	for _, a := range []model.AgentKind{model.ClaudeCode, model.Codex} {
		t.Run(a.String(), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			src, data := filepath.Join(root, "sources"), filepath.Join(root, "owned")
			original, materialized, tariff := "claude-switch.jsonl", "s.jsonl", portClaudeTariff
			if a == model.Codex {
				original, materialized, tariff = "codex-switch.jsonl", "rollout-switch.jsonl", portCodexTariffs
			}
			portWrite(t, filepath.Join(src, materialized), string(goldenRead(t, filepath.Join(goldenRepo(t), "testdata", "core-parity", "project-switch", original))))
			portWrite(t, filepath.Join(data, "pricing.toml"), tariff)
			o := portReportOptions(data, []report.SourcePlan{{Agent: a, Root: src}})
			now := time.Date(2026, 8, 7, 0, 0, 0, 0, time.UTC)
			o.AsOf, o.By, o.Agent = now, aggregate.ByProject, &a
			s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return now }})
			defer s.Close()
			cold := portPinnedGroupView(t, s, o, aggregate.ByProject)
			if len(cold.Groups) != 3 {
				t.Fatalf("cold groups: %+v", cold.Groups)
			}
			got := map[string]aggregate.Group{}
			for _, group := range cold.Groups {
				got[group.Key] = group
			}
			ga, gb := got["C:/test"], got["C:/bee"]
			if ga.Requests != 3 || gb.Requests != 2 || ga.CostUSD.IsZero() {
				t.Fatalf("cold group counts/cost: %+v", got)
			}
			hot := portPinnedGroupView(t, s, o, aggregate.ByProject)
			refreshOpts := o
			refreshOpts.Refresh = true
			refresh := portPinnedGroupView(t, s, refreshOpts, aggregate.ByProject)
			if !reflect.DeepEqual(cold.Groups, hot.Groups) || !reflect.DeepEqual(cold.Groups, refresh.Groups) {
				t.Fatal("cold, warm and forced-refresh group data differed")
			}
			want, err := ga.CostUSD.CheckedAdd(gb.CostUSD)
			if err != nil || want.String() != cold.Totals.CostUSD.String() {
				t.Fatalf("summary costs %s != %s: %v", want, cold.Totals.CostUSD, err)
			}
			h, err := s.QueryBegin(t.Context(), o, true)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Release(h.QueryID)
			for _, p := range []struct {
				key   string
				group aggregate.Group
				pages []int
			}{{"C:/test", ga, []int{2, 1}}, {"C:/bee", gb, []int{2}}} {
				limit := 2
				f := query.EventFilter{Project: &p.key, Limit: &limit}
				var value decimal.Decimal
				ids := map[string]bool{}
				for _, wantN := range p.pages {
					rows, err := s.QueryEvents(t.Context(), h.QueryID, f)
					if err != nil || rows.Total != p.group.Requests || len(rows.Rows) != wantN {
						t.Fatalf("%s page %+v %v", p.key, rows, err)
					}
					for _, r := range rows.Rows {
						if ids[r.RowID] || r.Project != p.key || r.Agent != a || r.CostUSD == nil {
							t.Fatalf("wrong project row %+v", r)
						}
						ids[r.RowID] = true
						value, err = value.CheckedAdd(*r.CostUSD)
						if err != nil {
							t.Fatal(err)
						}
						if p.key == "C:/bee" && (r.EventCWD == nil || (*r.EventCWD != "C:/bee" && *r.EventCWD != "C:/bee/123")) {
							t.Fatalf("lost claimed CWD %+v", r)
						}
					}
					f.Before = &rows.Rows[len(rows.Rows)-1].Cursor
				}
				empty, err := s.QueryEvents(t.Context(), h.QueryID, f)
				if err != nil || len(empty.Rows) != 0 || empty.Total != p.group.Requests || uint64(len(ids)) != p.group.Requests ||
					value.String() != p.group.CostUSD.String() {
					t.Fatalf("group+drill cost or paging changed: %s %d %s %v", value, len(ids), p.group.CostUSD, err)
				}
			}
		})
	}
}

func TestPortMergedProjectExactConservationAndFullPaging(t *testing.T) {
	build := func(t *testing.T, withCWD bool) (*report.Service, report.SummaryOptions) {
		t.Helper()
		root := testutil.RecycledTempDir(t)
		src, cx, data := filepath.Join(root, "claude"), filepath.Join(root, "codex"), filepath.Join(root, "owned")
		const project = "C:/synthetic/log"
		var c, d string
		for i := range 3 {
			cwd := ""
			if withCWD {
				cwd = fmt.Sprintf(`,"cwd":%q`, project)
			}
			modelName := "claude-sonnet-4-5"
			if i == 2 {
				modelName = "intentionally-unknown"
			}
			c += fmt.Sprintf(`{"type":"assistant","timestamp":"2026-07-11T00:00:0%dZ","sessionId":"claude","message":{"id":"m%d","model":%q,"usage":{"input_tokens":%d,"output_tokens":4,"cache_creation_input_tokens":2,"cache_read_input_tokens":3}}%s}`, i, i, modelName, 10+i, cwd) + "\n"
			d += fmt.Sprintf(`{"type":"event_msg","timestamp":"2026-07-11T09:00:0%dZ","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":%d,"output_tokens":13,"cached_input_tokens":3,"cache_write_input_tokens":5,"total_tokens":%d}}}}`, i, 30+i, 43+i) + "\n"
		}
		portWrite(t, filepath.Join(src, "project-slug", "session.jsonl"), c)
		portWrite(t, filepath.Join(cx, "rollout-project.jsonl"), `{"type":"session_meta","timestamp":"2026-07-11T08:00:00Z","payload":{"id":"codex","cwd":"C:/synthetic/log"}}`+"\n"+
			`{"type":"turn_context","timestamp":"2026-07-11T08:01:00Z","payload":{"model":"gpt-5.6-sol"}}`+"\n"+d)
		portWrite(t, filepath.Join(data, "pricing.toml"), portClaudeTariff+portCodexTariffs)
		o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}, {Agent: model.Codex, Root: cx}})
		o.By = aggregate.ByProject
		s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return portFrozenClock }})
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
		return s, o
	}
	s, o := build(t, true)
	all := portPinnedGroupView(t, s, o, aggregate.ByProject)
	const projectKey = "C:/synthetic/log"
	if len(all.Groups) != 2 || all.Groups[0].Key != projectKey || all.Groups[0].Requests != 6 || all.Totals.CostUSD.IsZero() {
		t.Fatalf("merged project %+v", all.Groups)
	}
	count := uint64(0)
	seenApps := map[model.AgentKind]int{}
	combined := aggregate.Group{}
	for _, scope := range []model.AgentKind{"", model.ClaudeCode, model.Codex} {
		in := o
		n := 6
		if scope != "" {
			in.Agent = &scope
			n = 3
			total := portPinnedGroupView(t, s, in, aggregate.ByProject).Totals
			combined.Requests += total.Requests
			combined.Tokens = combined.Tokens.Add(total.Tokens)
			combined.UnknownPricing = combined.UnknownPricing || total.UnknownPricing
			combined.UnknownTokens = combined.UnknownTokens.Add(total.UnknownTokens)
			var err error
			combined.CostUSD, err = combined.CostUSD.CheckedAdd(total.CostUSD)
			if err != nil {
				t.Fatal(err)
			}
		}
		h, err := s.QueryBegin(t.Context(), in, true)
		if err != nil {
			t.Fatal(err)
		}
		k, l := projectKey, 2
		f := query.EventFilter{Project: &k, Limit: &l}
		ids := map[string]bool{}
		for len(ids) < n {
			p, err := s.QueryEvents(t.Context(), h.QueryID, f)
			if err != nil || p.Total != uint64(n) || len(p.Rows) != min(l, n-len(ids)) {
				t.Fatalf("scope=%s bad page %+v %v", scope, p, err)
			}
			for _, r := range p.Rows {
				if ids[r.RowID] || r.Project != k || (scope != "" && r.Agent != scope) {
					t.Fatalf("foreign or repeated project row %+v", r)
				}
				ids[r.RowID] = true
				if scope == "" {
					seenApps[r.Agent]++
					count++
				}
			}
			f.Before = &p.Rows[len(p.Rows)-1].Cursor
		}
		s.Release(h.QueryID)
	}
	if count != 6 || seenApps[model.ClaudeCode] != 3 || seenApps[model.Codex] != 3 {
		t.Fatalf("combined app evidence %v", seenApps)
	}
	equalTotals := func(a, b aggregate.Group) bool {
		return a.Requests == b.Requests && reflect.DeepEqual(a.Tokens, b.Tokens) &&
			a.CostUSD.String() == b.CostUSD.String() && a.UnknownPricing == b.UnknownPricing &&
			reflect.DeepEqual(a.UnknownTokens, b.UnknownTokens)
	}
	if !equalTotals(all.Totals, combined) {
		t.Fatalf("merged totals %+v vs summed sources %+v", all.Totals, combined)
	}
	split, opt := build(t, false)
	splitReport := portPinnedGroupView(t, split, opt, aggregate.ByProject)
	if len(splitReport.Groups) != 3 || !equalTotals(all.Totals, splitReport.Totals) {
		t.Fatalf("project split changed usage: %+v", splitReport)
	}
}
