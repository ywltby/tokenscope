package integration_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func aliasDrillRawMD(t *testing.T, root, entries string) {
	t.Helper()
	portWrite(t, filepath.Join(root, "data", "pricing-modelsdev.json"), `{"v":4,"synced_at":"2026-11-19T00:00:00Z","entries":`+entries+"}")
}

func aliasDrillOnlyRollups(t *testing.T, rows []query.EventRow, want int) {
	t.Helper()
	count := 0
	for _, r := range rows {
		if r.Rollup != nil {
			count++
		}
	}
	if count != want {
		t.Fatalf("want %d rollup rows, got %d: %+v", want, count, rows)
	}
}

func TestRoutedModelDrillAndPricing(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	const official = "deepseek/deepseek-v4.1-flash"
	const route = "commandcode-plan/" + official
	const bare = "deepseek-v4.1-flash"
	const key = "deepseek/deepseekv41flash"
	aliasDrillRawMD(t, root, `[{"id":"deepseek/deepseek-v4.1-flash","input":2,"output":5},
		{"id":"other/deepseek-v4.1-flash","name":"Private Flash","input":3,"output":6}]`)
	var events []history.EventWrite
	for i, raw := range []string{route, bare, official, "other/" + bare} {
		events = append(events, aliasReviewWriteEvent(t, i, fmt.Sprintf("2026-05-28T0%d:00:00Z", i), raw, 1000, nil))
	}
	aliasReviewWrite(t, root, events, aliasReviewRollup(t, "2026-05-27", route, "1.5", 7, model.TokenCounts{Input: 3000}))
	opts := aliasReviewOptions(root, aggregate.ByModel)
	s := portModelService(t, opts)
	view, groups := aliasReviewGroups(t, s, opts)
	g := groups[key]
	if len(groups) != 2 || g.Label == nil || *g.Label != "DeepSeek V4.1 Flash" || g.Requests != 10 ||
		g.Tokens.Input.String() != "6000" || portFeeValue(g.TotalCostUSD) != "1.506" || view.Totals.Requests != 11 {
		t.Fatalf("unexpected model groups: %+v", groups)
	}
	for _, filter := range []string{key, route, bare, official, modelid.IdentityKey(route)} {
		page, err := s.QueryEvents(t.Context(), view.QueryID, query.EventFilter{Model: &filter})
		if err != nil || page.Total != 4 || len(page.Rows) != 4 || page.ModelKey != key {
			t.Fatalf("filter %q resolved to %q, total %d: %v", filter, page.ModelKey, page.Total, err)
		}
		rows := page.Rows
		if rows[0].Model != official || rows[1].Model != bare || rows[2].Model != route || aliasReviewCostSum(t, rows[:3]) != "0.006" ||
			rows[3].Rollup == nil || rows[3].Rollup.Label != *g.Label || !slices.Equal(rows[3].Rollup.Models, []string{route}) {
			t.Fatalf("lost raw model, fee or rollup label for %q: %+v", filter, rows)
		}
	}
}

func TestRoutedModelVersionsAndRestoredKeys(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	const v4 = "deepseek/deepseek-v4-flash"
	const flash = "deepseek/deepseek-v4.1-flash"
	sets := []struct {
		id, label string
		spellings []string
	}{
		{v4, "DeepSeek V4 Flash", []string{v4, "DeepSeek-V4-Flash", "deepseek-v4-flash"}},
		{flash, "DeepSeek V4.1 Flash", []string{flash, "group/deepseek-v4-1-flash", "auto/deepseek-v4.1-flash", "cafecode/deepseek-v4.1-flash"}},
		{flash + "-1017", "DeepSeek V4.1 Flash 1017", []string{"deepseek-v4.1-flash-1017", "remote-magpie/modelarts-maas/deepseek-v4.1-flash-1017", "clinepass/cline-pass/deepseek-v4.1-flash-1017"}},
	}
	aliasDrillRawMD(t, root, `[{"id":"deepseek/deepseek-v4-flash","canonical_model_id":"deepseek/deepseek-v4.1-flash-1017","input":1,"output":5}]`)
	var events []history.EventWrite
	for _, set := range sets {
		for _, raw := range set.spellings {
			i := len(events)
			events = append(events, aliasReviewWriteEvent(t, i, fmt.Sprintf("2026-05-28T01:%02d:00Z", i), raw, 1000, nil))
		}
	}
	aliasReviewWrite(t, root, events)
	opts := aliasReviewOptions(root, aggregate.ByModel)
	s := portModelService(t, opts)
	view, groups := aliasReviewGroups(t, s, opts)
	if len(groups) != len(sets) || view.Totals.Requests != uint64(len(events)) {
		t.Fatalf("unexpected totals: %d groups, %d requests", len(groups), view.Totals.Requests)
	}
	for _, set := range sets {
		key := modelid.IdentityKey(set.id)
		group := groups[key]
		n := uint64(len(set.spellings))
		if group.Label == nil || *group.Label != set.label || group.Requests != n || group.Tokens.Input.String() != fmt.Sprint(n*1000) {
			t.Fatalf("group %s: %+v", key, group)
		}
		for _, raw := range set.spellings {
			old := modelid.IdentityKey(raw)
			rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &old}, n)
			for i, row := range rows {
				if row.Model != set.spellings[len(rows)-1-i] {
					t.Fatalf("filter %s returned %q at %d", old, row.Model, i)
				}
			}
		}
	}
}

// model_alias_rollup_drilldown.rs:252/368/430. Distinct versions, empty
// variants, independent models and ambiguous bare IDs all keep their rows.
func TestPortAliasDrillNamedVersusConfirmedIdentity(t *testing.T) {
	t.Run("single_official_fable_snapshot", func(t *testing.T) {
		dir := testutil.RecycledTempDir(t)
		aliasReviewMD(t, dir, []string{"anthropic"}, true, true)
		aliasReviewFixtureLog(t, dir)
		opts := aliasReviewOptions(dir, aggregate.ByModel)
		s := portModelService(t, opts)
		view, groups := aliasReviewGroups(t, s, opts)
		g := groups[aliasReviewFableKey]
		if len(groups) != 1 || g.Label == nil || *g.Label != "Claude Fable 5.2" || g.Requests != 5 || g.Tokens.Input.String() != "5000" ||
			g.Tokens.Output.String() != "2500" || g.CostUSD.String() != "0.0525" || portFeeValue(g.TotalCostUSD) != "0.0525" {
			t.Fatalf("single official Fable fixture: %+v", groups)
		}
		for _, raw := range []string{aliasReviewFableKey, aliasReviewOfficial, aliasReviewBare} {
			rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &raw}, 5)
			got := map[string]int{}
			for _, r := range rows {
				got[r.Model]++
			}
			if got[aliasReviewOfficial] != 2 || got[aliasReviewBare] != 3 || aliasReviewCostSum(t, rows) != "0.0525" {
				t.Fatalf("%s: raw IDs or aggregate accounting lost: %+v", raw, rows)
			}
			aliasDrillOnlyRollups(t, rows, 0)
		}
	})
	for _, tc := range []struct {
		name, md string
		models   []string
	}{
		{"variants_and_same_name", `[{"id":"anthropic/claude-fable-5.2","name":"Claude Fable 5.2","input":3.0,"output":15.0,"cache_write":3.75,"cache_read":0.3},
			{"id":"zenmux/claude-fable-5-2","name":"Independent Demo","input":2.0,"output":4.0},
			{"id":"vendor/fable-five-two","name":"Claude Fable 5.2","input":1.0,"output":5.0,"cache_write":1.25,"cache_read":0.1}]`,
			[]string{aliasReviewOfficial, "claude-fable-5-2-20261101", "claude-fable-5-2:free", "claude-fable-5-2:", "zenmux/claude-fable-5-2", "vendor/fable-five-two"}},
		{"ambiguous_bare", `[{"id":"lab/demo-4-7","name":"Demo 4.7","input":3.0,"output":15.0},{"id":"mirror/demo-4-7","name":"Demo 4.7","input":1.0,"output":5.0}]`, []string{"demo-4-7", "lab/demo-4-7", "mirror/demo-4-7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testutil.RecycledTempDir(t)
			aliasDrillRawMD(t, dir, tc.md)
			var events []history.EventWrite
			for i, raw := range tc.models {
				event := aliasReviewWriteEvent(t, i, fmt.Sprintf("2026-11-10T09:0%d:00Z", i), raw, 1000, nil)
				if tc.name == "variants_and_same_name" {
					event.Tokens.Output = 500
				}
				events = append(events, event)
			}
			aliasReviewWrite(t, dir, events)
			opts := aliasReviewOptions(dir, aggregate.ByModel)
			s := portModelService(t, opts)
			view, groups := aliasReviewGroups(t, s, opts)
			if len(groups) != len(tc.models) {
				t.Fatalf("different identities merged: %+v", groups)
			}
			for _, raw := range tc.models {
				key := modelid.Parse(raw).IdentityKey()
				g := groups[key]
				row := aliasReviewDrill(t, s, view, query.EventFilter{Model: &key}, 1)[0]
				if g.Requests != 1 || row.Model != raw {
					t.Fatalf("%s changed structural key or raw ID %+v / %+v", raw, g, row)
				}
			}
		})
	}
}

const aliasDrillOpusKey = "anthropic/claudeopus47"
const aliasDrillOfficialOpus = "anthropic/claude-opus-4-7"

func aliasDrillProjects(t *testing.T, root string, rates bool, includePrevious bool, cost string) {
	t.Helper()
	aliasReviewMD(t, root, []string{"anthropic"}, false, rates)
	a, b := "proj-a", "proj-b"
	ev := []history.EventWrite{aliasReviewWriteEvent(t, 0, "2026-05-28T01:00:00Z", aliasReviewOpus, 100, &a),
		aliasReviewWriteEvent(t, 1, "2026-05-28T13:00:00Z", aliasReviewOpus, 200, &a)}
	if includePrevious {
		ev = append(ev, aliasReviewWriteEvent(t, 2, "2026-05-27T10:00:00Z", aliasReviewOpus, 50, &b))
	}
	aliasReviewWrite(t, root, ev, aliasReviewRollup(t, "2026-05-28", aliasDrillOfficialOpus, cost, 10, model.TokenCounts{Input: 1000}))
}

// model_alias_rollup_drilldown.rs:474/796/860/954/1041. Matching the model,
// day, project and agent is exercised through the same collected snapshot.
func TestPortAliasDrillMixedCoverageAndCursor(t *testing.T) {
	t.Run("all_null_price_snapshot_confirms_opus_coverage", func(t *testing.T) {
		dir := testutil.RecycledTempDir(t)
		aliasDrillProjects(t, dir, false, false, "1.5")
		opts := aliasReviewOptions(dir, aggregate.ByModel)
		s := portModelService(t, opts)
		view, groups := aliasReviewGroups(t, s, opts)
		if len(groups) != 1 || view.Totals.Requests != 11 || view.Totals.Tokens.Input.String() != "1200" || portFeeValue(view.Totals.TotalCostUSD) != "1.5" {
			t.Fatalf("same-day Opus aliases were double-counted: %+v", view)
		}
		key := aliasDrillOpusKey
		rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &key}, 3)
		aliasDrillOnlyRollups(t, rows, 1)
		if rows[0].CoveredByRollup != nil || rows[1].CoveredByRollup == nil || *rows[1].CoveredByRollup != "2026-05-28" ||
			rows[2].Rollup.Day != "2026-05-28" || rows[2].Rollup.Requests != 10 {
			t.Fatalf("post-snapshot or covered Opus row changed: %+v", rows)
		}
	})
	t.Run("mixed_set_filters_and_cursor_resume", func(t *testing.T) {
		root := testutil.RecycledTempDir(t)
		aliasDrillProjects(t, root, true, true, "2.0")
		opts := aliasReviewOptions(root, aggregate.ByModel)
		s := portModelService(t, opts)
		view, groups := aliasReviewGroups(t, s, opts)
		key, bare := aliasDrillOpusKey, aliasReviewOpus
		g := groups[key]
		if len(groups) != 1 || g.Requests != 12 || g.Tokens.Input.String() != "1250" || portFeeValue(g.TotalCostUSD) != "2.00075" {
			t.Fatalf("mixed source-day accounting incorrect: %+v", groups)
		}
		rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &key}, 4)
		var kept []query.EventRow
		var counted uint64
		var toks model.BigTokenCounts
		for _, r := range rows {
			if r.CoveredByRollup != nil {
				if *r.CoveredByRollup != "2026-05-28" || r.Input.String() != "100" {
					t.Fatalf("incorrect covered native row: %+v", r)
				}
				continue
			}
			kept = append(kept, r)
			toks = toks.Add(model.BigTokenCounts{Input: r.Input, Output: r.Output, CacheWrite: r.CacheWrite, CacheRead: r.CacheRead})
			if r.Rollup != nil {
				counted += r.Rollup.Requests
			} else {
				counted++
			}
		}
		if counted != g.Requests || toks.Total().Cmp(g.Tokens.Total()) != 0 || aliasReviewCostSum(t, kept) != "2.00075" {
			t.Errorf("summary and noncovered native + CCS drill cannot reconcile: %+v", rows)
		}
		for _, tc := range []struct {
			day, proj string
			count     uint64
			rollup    int
		}{{"2026-05-28", "", 3, 1}, {"2026-05-27", "", 1, 0}, {"", "proj-b", 1, 0}, {"", "proj-a", 2, 0}} {
			var f query.EventFilter
			if tc.day != "" {
				f.Day = &tc.day
			}
			if tc.proj != "" {
				f.Project = &tc.proj
			}
			aliasDrillOnlyRollups(t, aliasReviewDrill(t, s, view, f, tc.count), tc.rollup)
		}
		aliasReviewDrill(t, s, view, query.EventFilter{Model: &bare}, 4)
		codex := model.Codex
		codexOpts := opts
		codexOpts.Agent = &codex
		codexView, _ := aliasReviewGroups(t, s, codexOpts)
		aliasReviewDrill(t, s, codexView, query.EventFilter{}, 0)

		type rowType struct {
			stamp string
			daily bool
		}
		want := []rowType{{"2026-05-28 21:00:00", false}, {"2026-05-28 09:00:00", false}, {"2026-05-27 18:00:00", false}, {"2026-05-28", true}}
		for _, limit := range []int{1, 2} {
			var seen []rowType
			f := query.EventFilter{Model: &key, Limit: &limit}
			for page := 0; ; page++ {
				got, err := s.QueryEvents(t.Context(), view.QueryID, f)
				if err != nil || got.Total != 4 || page > 4 {
					t.Fatalf("unstable paging: got %+v err %v", got, err)
				}
				if len(got.Rows) == 0 {
					break
				}
				for _, r := range got.Rows {
					seen = append(seen, rowType{r.TS, r.Rollup != nil})
				}
				f.Before = &got.Rows[len(got.Rows)-1].Cursor
			}
			if !slices.Equal(seen, want) {
				t.Errorf("limit %d lost/duplicated/reordered row: %+v", limit, seen)
			}
		}

		limit := 2
		first, err := s.QueryEvents(t.Context(), view.QueryID, query.EventFilter{Model: &bare, Limit: &limit})
		if err != nil || len(first.Rows) != 2 {
			t.Fatalf("first page %+v / %v", first, err)
		}
		f := query.EventFilter{Model: &key, Limit: &limit, Before: &first.Rows[1].Cursor}
		second, err := s.QueryEvents(t.Context(), view.QueryID, f)
		if err != nil || len(second.Rows) != 2 || second.Rows[1].TS != "2026-05-28" {
			t.Fatalf("cross-alias resume %+v / %v", second, err)
		}
		var old map[string]json.RawMessage
		if err := json.Unmarshal([]byte(*f.Before), &old); err != nil {
			t.Fatal(err)
		}
		delete(old, "kind")
		delete(old, "ridx")
		b, err := json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		legacy := string(b)
		f.Before = &legacy
		legacyPage, err := s.QueryEvents(t.Context(), view.QueryID, f)
		if err != nil || len(legacyPage.Rows) != 2 || legacyPage.Rows[0].TS != second.Rows[0].TS {
			t.Fatalf("legacy event cursor %+v / %v", legacyPage, err)
		}
	})
	t.Run("detail_only_partial_day_and_source_zone_mismatch", func(t *testing.T) {
		root := testutil.RecycledTempDir(t)
		aliasDrillProjects(t, root, true, true, "2.0")
		opts := aliasReviewOptions(root, aggregate.ByModel)
		s := portModelService(t, opts)
		detail := opts
		detail.Rollups = report.DetailOnly
		view, _ := aliasReviewGroups(t, s, detail)
		aliasDrillOnlyRollups(t, aliasReviewDrill(t, s, view, query.EventFilter{}, 3), 0)
		instant := opts
		from, to := "2026-05-28T00:30", "2026-05-28T23:00"
		instant.Range.StartAt, instant.Range.EndAt = &from, &to
		view, _ = aliasReviewGroups(t, s, instant)
		aliasDrillOnlyRollups(t, aliasReviewDrill(t, s, view, query.EventFilter{}, 2), 0)
		timezone := "UTC"
		utc := opts
		utc.Timezone, utc.By = &timezone, aggregate.ByDay
		view, _ = aliasReviewGroups(t, s, utc)
		if view.Totals.Tokens.Input.String() != "350" {
			t.Fatalf("mismatched source day unexpectedly included: %+v", view.Totals)
		}
		aliasDrillOnlyRollups(t, aliasReviewDrill(t, s, view, query.EventFilter{}, 3), 0)
	})
}

// model_alias_rollup_drilldown.rs:585/693. A day row has live cost/source
// fields but must not invent project attribution or a request identifier.
func TestPortAliasDrillOpusDayMetadataAndProviderMerge(t *testing.T) {
	for _, multiple := range []bool{false, true} {
		t.Run(fmt.Sprintf("multiple_providers_%t", multiple), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			aliasReviewMD(t, root, []string{"anthropic"}, false, true)
			older := aliasReviewRollup(t, "2026-05-28", aliasReviewOpus, "42.5", 223, portTokens(100_000_000, 5_000_000, 2_000_000, 3_000_000))
			newer := aliasReviewRollup(t, "2026-05-29", aliasReviewOpus, "1.25", 11, portTokens(100_000, 50_000, 20_000, 28_123))
			requests, tokens, cost, rowCount := uint64(234), "110198123", "43.75", uint64(2)
			if multiple {
				older = aliasReviewRollup(t, "2026-05-28", aliasReviewOpus, "1", 10, portTokens(600, 0, 0, 0))
				newer = aliasReviewRollup(t, "2026-05-28", aliasDrillOfficialOpus, "0.5", 5, portTokens(400, 0, 0, 0))
				newer.ProviderID = "p2"
				requests, tokens, cost, rowCount = 15, "1000", "1.5", 1
			}
			aliasReviewWrite(t, root, nil, older, newer)
			opts := aliasReviewOptions(root, aggregate.ByModel)
			s := portModelService(t, opts)
			view, groups := aliasReviewGroups(t, s, opts)
			key := aliasDrillOpusKey
			g := groups[key]
			if len(groups) != 1 || g.Requests != requests || g.Tokens.Total().String() != tokens || portFeeValue(g.TotalCostUSD) != cost || g.Label == nil || *g.Label != "Claude Opus 4.7" || g.CostDetail != "rollup_only" || g.SourceCostState != "full" {
				t.Fatalf("Opus day projection changed count, buckets or label: %+v", groups)
			}
			rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &key}, rowCount)
			aliasDrillOnlyRollups(t, rows, int(rowCount))
			for i, r := range rows {
				m := r.Rollup
				want, models := newer, []string{aliasReviewOpus}
				if i == 1 {
					want = older
				}
				wantCost := portFeeValue(want.SourceCostUSD)
				if multiple {
					want.RequestCount = requests
					want.Tokens = portTokens(1000, 0, 0, 0)
					wantCost = "1.5"
					models = []string{aliasDrillOfficialOpus, aliasReviewOpus}
				}
				if r.TS != want.Day || r.Agent != model.ClaudeCode || r.Project != "" || r.RecordID != "" || r.SessionID != "" ||
					r.Input.String() != fmt.Sprint(want.Tokens.Input) || r.Output.String() != fmt.Sprint(want.Tokens.Output) ||
					r.CacheWrite.String() != fmt.Sprint(want.Tokens.CacheWrite) || r.CacheRead.String() != fmt.Sprint(want.Tokens.CacheRead) ||
					m.Day != want.Day || m.Requests != want.RequestCount || m.SourceTZ != "Asia/Shanghai" || m.Label != "Claude Opus 4.7" || !slices.Equal(m.Models, models) ||
					portFeeValue(m.TotalCostUSD) != wantCost || portFeeValue(m.SourceCostUSD) != wantCost || m.SourceCostState == nil || *m.SourceCostState != "full" ||
					m.CostDetail != "rollup_only" || m.CostPartiallyUnknown || portFeeValue(r.CostUSD) != wantCost {
					t.Fatalf("row metadata is not grounded in the original provider/day observations: %+v / %+v", r, m)
				}
			}
		})
	}
}

// model_alias_rollup_drilldown.rs:1098. Existing history identity columns
// must remain unchanged when a freshly loaded snapshot confirms an alias.
func TestPortAliasDrillUpgradeUsesSnapshotWithoutReimport(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ev := []history.EventWrite{
		aliasReviewWriteEvent(t, 0, "2026-11-10T09:00:00Z", "lab/demo-4-7", 1000, nil),
		aliasReviewWriteEvent(t, 1, "2026-11-10T09:05:00Z", "mirror/demo-4-7", 1000, nil),
	}
	ev[0].Tokens.Output, ev[1].Tokens.Output = 500, 500
	aliasReviewWrite(t, root, ev)
	readKeys := func() []string {
		t.Helper()
		db, err := sqliteengine.OpenReadOnly(filepath.Join(root, "data", "history.db"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		}()
		rows, err := db.QueryContext(t.Context(), "SELECT DISTINCT model_identity FROM usage_events ORDER BY model_identity")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	want := []string{"lab/demo47", "mirror/demo47"}
	before := readKeys()
	if !slices.Equal(before, want) {
		t.Fatalf("initial SQL identities=%v want %v", before, want)
	}
	opt := aliasReviewOptions(root, aggregate.ByModel)
	s := portModelService(t, opt)
	_, groups := aliasReviewGroups(t, s, opt)
	if len(groups) != 2 {
		t.Fatalf("aliases merged before evidence: %+v", groups)
	}
	aliasDrillRawMD(t, root, `[{"id":"mirror/demo-4-7","canonical_model_id":"lab/demo-4-7","name":"Demo 4.7","input":2.0,"output":4.0}]`)
	fresh := portModelService(t, opt)
	_, groups = aliasReviewGroups(t, fresh, opt)
	if len(groups) != 1 || groups["lab/demo47"].Requests != 2 {
		t.Fatalf("new snapshot did not immediately update grouping: %+v", groups)
	}
	after := readKeys()
	if !slices.Equal(after, before) {
		t.Fatalf("grouping change rewrote stored identities: %v -> %v", before, after)
	}
}

// model_alias_rollup_drilldown.rs:1162. Actual persisted rollup rows cover
// four distinct combinations of evidence and missing data, not a zero default.
func TestPortAliasDrillFourAmountEvidenceStates(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	aliasDrillRawMD(t, root, `[{"id":"vendor/m-est","name":null,"input":2.0,"output":4.0,"cache_write":0,"cache_read":0},{"id":"vendor/m-partial","name":null,"input":2.0,"output":null}]`)
	const day = "2026-06-01"
	var daily []history.DailyRollupWrite
	cases := []struct {
		raw, fee, total string
		req             uint64
		tokens          model.TokenCounts
	}{
		{"m-zero", "0", "0", 3, portTokens(1000, 0, 0, 0)},
		{"m-est", "", "4", 4, portTokens(1_000_000, 500_000, 0, 0)},
		{"m-partial", "", "2", 5, portTokens(1_000_000, 500_000, 0, 0)},
		{"m-none", "", "", 6, portTokens(700, 0, 0, 0)},
	}
	for _, tc := range cases {
		row := aliasReviewRollup(t, day, tc.raw, "0", tc.req, tc.tokens)
		if tc.fee == "" {
			row.SourceCostUSD = nil
		}
		daily = append(daily, row)
	}
	aliasReviewWrite(t, root, nil, daily...)
	opts := aliasReviewOptions(root, aggregate.ByModel)
	s := portModelService(t, opts)
	view, groups := aliasReviewGroups(t, s, opts)
	if len(groups) != 4 {
		t.Fatalf("lost evidence states: %+v", groups)
	}
	aliasDrillOnlyRollups(t, aliasReviewDrill(t, s, view, query.EventFilter{}, 4), 4)
	for _, tc := range cases {
		key := strings.ReplaceAll(tc.raw, "-", "")
		g := groups[key]
		r := aliasReviewDrill(t, s, view, query.EventFilter{Model: &key}, 1)[0]
		m := r.Rollup
		state := ""
		if m != nil && m.SourceCostState != nil {
			state = *m.SourceCostState
		}
		if m == nil || m.Requests != g.Requests || m.Day != day || m.CostDetail != "rollup_only" || portFeeValue(m.TotalCostUSD) != portFeeValue(g.TotalCostUSD) ||
			portFeeValue(m.SourceCostUSD) != portFeeValue(g.SourceCostUSD) || state != g.SourceCostState || m.HasEstimatedCost != g.HasEstimatedCost || m.CostPartiallyUnknown != g.CostPartiallyUnknown ||
			m.UnknownTokens.Input.Cmp(g.UnknownTokens.Input) != 0 || m.UnknownTokens.Output.Cmp(g.UnknownTokens.Output) != 0 || portFeeValue(g.TotalCostUSD) != tc.total {
			t.Errorf("financial evidence mismatch group %+v row %+v / %+v", g, r, m)
		}
	}
	if groups["mzero"].SourceCostState != "full" || !groups["mest"].HasEstimatedCost || !groups["mpartial"].CostPartiallyUnknown ||
		groups["mpartial"].UnknownTokens.Output.String() != "500000" || groups["mnone"].UnknownTokens.Input.String() != "700" {
		t.Fatalf("rollup fee evidence flags changed: %+v", groups)
	}
}

// model_alias_rollup_drilldown.rs:1299. Same-second row IDs remain distinct;
// later-day CCS rows and later native rows shift page positions, not identity.
func TestPortAliasDrillRefreshPreservesRowIdentityAndExpiresOldCursor(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	aliasReviewMD(t, root, []string{"anthropic"}, false, true)
	type record struct {
		id, stamp     string
		input, output int
	}
	log := func(session string, events []record) {
		t.Helper()
		var body strings.Builder
		for _, e := range events {
			fmt.Fprintf(&body, `{"type":"assistant","timestamp":%q,"sessionId":%q,"message":{"id":%q,"model":"claude-opus-4-7","usage":{"input_tokens":%d,"output_tokens":%d,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`+"\n",
				e.stamp, session, e.id, e.input, e.output)
		}
		portWrite(t, filepath.Join(root, "claude", "proj", session+".jsonl"), body.String())
	}
	log("s1", []record{{"m-same-1", "2026-05-29T10:00:00.100Z", 100, 50}, {"m-same-2", "2026-05-29T10:00:00.100Z", 120, 60}, {"m-early", "2026-05-29T09:00:00.000Z", 80, 40}})
	aliasReviewWrite(t, root, nil, aliasReviewRollup(t, "2026-05-27", aliasReviewOpus, "1", 15, portTokens(1000, 500, 0, 0)),
		aliasReviewRollup(t, "2026-05-26", aliasReviewOpus, "0.5", 8, portTokens(800, 400, 0, 0)))
	opts := aliasReviewOptions(root, aggregate.ByModel)
	s := portModelService(t, opts)
	first, _ := aliasReviewGroups(t, s, opts)
	limit := 50
	rows := aliasReviewDrill(t, s, first, query.EventFilter{Limit: &limit}, 5)
	identity := func(rows []query.EventRow) map[string]query.EventRow {
		items := map[string]query.EventRow{}
		for _, r := range rows {
			if r.Rollup != nil {
				items[r.Rollup.Day] = r
			} else {
				items[r.RecordID] = r
			}
		}
		return items
	}
	before := identity(rows)
	if !strings.HasPrefix(before["m-same-1"].RowID, "event:") || !strings.HasPrefix(before["m-same-2"].RowID, "event:") ||
		before["m-same-1"].RowID == before["m-same-2"].RowID || !strings.HasPrefix(before["2026-05-27"].RowID, "rollup:") ||
		!strings.HasPrefix(before["2026-05-26"].RowID, "rollup:") || before["2026-05-27"].RowID == before["2026-05-26"].RowID {
		t.Fatalf("initial same-second and daily row IDs do not uniquely identify facts: %+v", rows)
	}
	log("s2", []record{{"m-fresh-1", "2026-05-29T12:00:00.000Z", 200, 90}, {"m-fresh-2", "2026-05-29T11:00:00.000Z", 180, 70}})
	latest := aliasReviewRollup(t, "2026-05-28", aliasReviewOpus, "2", 30, portTokens(2000, 900, 0, 0))
	latest.ProviderID = "p2"
	aliasReviewWrite(t, root, nil, latest)
	second, _ := aliasReviewGroups(t, s, opts)
	if second.QueryID == first.QueryID {
		t.Fatal("refresh did not open new query")
	}
	after := identity(aliasReviewDrill(t, s, second, query.EventFilter{Limit: &limit}, 8))
	for key, old := range before {
		now := after[key]
		if now.Cursor == old.Cursor || now.RowID != old.RowID {
			t.Errorf("fact %q ID or cursor did not preserve correct scope: %s/%s -> %s/%s", key, old.RowID, old.Cursor, now.RowID, now.Cursor)
		}
	}
	stale := before["m-same-1"].Cursor
	if _, err := s.QueryEvents(t.Context(), second.QueryID, query.EventFilter{Limit: &limit, Before: &stale}); !errors.Is(err, query.ErrQueryExpired) {
		t.Fatalf("fresh query accepted stale cursor: %v", err)
	}
}
