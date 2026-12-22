package integration_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const aliasReviewOfficial = "anthropic/claude-fable-5.2"
const aliasReviewBare = "claude-fable-5-2"
const aliasReviewFableKey = "anthropic/claudefable52"
const aliasReviewOpus = "claude-opus-4-7"

var aliasReviewChannels = []string{"anthropic", "openrouter", "zenmux", "deepinfra", "bedrock", "vertex", "azure", "groq", "together", "fireworks", "perplexity", "xai", "mistral", "cohere", "ai21", "nlpcloud", "replicate", "huggingface", "sambanova", "cerebras", "lambda", "ovhcloud", "scaleway", "upstage"}

func aliasReviewStamp(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func aliasReviewOptions(root string, by aggregate.GroupBy) report.SummaryOptions {
	claude := filepath.Join(root, "claude")
	opts := portModelOptions(filepath.Join(root, "data"), []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}})
	opts.By = by
	opts.AsOf = time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	opts.AcceptanceRoot = root
	return opts
}

func aliasReviewMD(t *testing.T, root string, channels []string, fable, rates bool) {
	t.Helper()
	type entry struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		Input      *string `json:"input"`
		Output     *string `json:"output"`
		CacheWrite *string `json:"cache_write"`
		CacheRead  *string `json:"cache_read"`
	}
	input, output, write, read := "3.0", "15.0", "3.75", "0.3"
	leaf, name := aliasReviewOpus, "Claude Opus 4.7"
	if fable {
		leaf, name = "claude-fable-5.2", "Claude Fable 5.2"
	}
	snapshot := struct {
		V       int     `json:"v"`
		Stamp   string  `json:"synced_at"`
		Entries []entry `json:"entries"`
	}{V: 4, Stamp: "2026-11-19T00:00:00Z"}
	for _, channel := range channels {
		e := entry{ID: channel + "/" + leaf, Name: name}
		if rates {
			e.Input, e.Output, e.CacheWrite, e.CacheRead = &input, &output, &write, &read
		}
		snapshot.Entries = append(snapshot.Entries, e)
	}
	buf, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	portWrite(t, filepath.Join(root, "data", "pricing-modelsdev.json"), string(buf))
}

func aliasReviewFixtureLog(t *testing.T, root string) {
	t.Helper()
	// Keep the exact s1/s2 split and original raw IDs in the native parser path.
	for a, fixture := range [][]struct{ at, raw string }{
		{{"09:00", aliasReviewOfficial}, {"09:05", aliasReviewOfficial}, {"09:10", aliasReviewBare}},
		{{"10:00", aliasReviewBare}, {"10:05", aliasReviewBare}},
	} {
		var log strings.Builder
		for b, row := range fixture {
			fmt.Fprintf(&log, `{"type":"assistant","timestamp":%q,"sessionId":%q,"message":{"id":%q,"model":%q,"usage":{"input_tokens":1000,"output_tokens":500,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`+"\n",
				"2026-11-10T"+row.at+":00.000+08:00", fmt.Sprintf("s%d", a+1), fmt.Sprintf("m%d", a*3+b+1), row.raw)
		}
		portWrite(t, filepath.Join(root, "claude", "proj", fmt.Sprintf("s%d.jsonl", a+1)), log.String())
	}
}

func aliasReviewGroups(t *testing.T, s *report.Service, opt report.SummaryOptions) (report.SummaryReport, map[string]aggregate.Group) {
	t.Helper()
	view, err := s.Summary(t.Context(), opt)
	if err != nil {
		t.Fatal(err)
	}
	groups := make(map[string]aggregate.Group)
	for _, g := range view.Groups {
		if g.Key != "合计" {
			groups[g.Key] = g
		}
	}
	return view, groups
}

func aliasReviewDrill(t *testing.T, s *report.Service, view report.SummaryReport, filter query.EventFilter, total uint64) []query.EventRow {
	t.Helper()
	page, err := s.QueryEvents(t.Context(), view.QueryID, filter)
	if err != nil || page.Total != total || uint64(len(page.Rows)) != total {
		t.Fatalf("drill expected %d rows, got %+v / %v", total, page, err)
	}
	return page.Rows
}

func aliasReviewCostSum(t *testing.T, rows []query.EventRow) string {
	t.Helper()
	var sum decimal.Decimal
	for _, r := range rows {
		if r.CostUSD != nil {
			var err error
			sum, err = sum.CheckedAdd(*r.CostUSD)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	return sum.String()
}

// model_alias_rollup_review.rs:345/412. Five native Claude requests
// must merge, even with 24 competing prices, different order or no snapshot.
func TestPortModelAliasReviewFableNativeSummaryAndDrill(t *testing.T) {
	shuffled := append(slices.Clone(aliasReviewChannels[7:]), aliasReviewChannels[:7]...)
	slices.Reverse(shuffled)
	for _, tc := range []struct {
		name     string
		channels []string
	}{{"twenty_four", aliasReviewChannels}, {"few_without_official", []string{"zenmux", "deepinfra", "groq"}}, {"reordered", shuffled}, {"no_snapshot", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			if err := os.MkdirAll(filepath.Join(root, "data"), 0700); err != nil {
				t.Fatal(err)
			}
			if tc.channels != nil {
				aliasReviewMD(t, root, tc.channels, true, true)
			}
			aliasReviewFixtureLog(t, root)
			opt := aliasReviewOptions(root, aggregate.ByModel)
			s := portModelService(t, opt)
			view, groups := aliasReviewGroups(t, s, opt)
			g := groups[aliasReviewFableKey]
			if len(groups) != 1 || g.Requests != 5 || g.Tokens.Input.String() != "5000" || g.Tokens.Output.String() != "2500" || !g.Tokens.CacheWrite.IsZero() || !g.Tokens.CacheRead.IsZero() {
				t.Fatalf("confirmed Fable spellings not conserved: %+v", groups)
			}
			if tc.channels == nil && g.TotalCostUSD != nil {
				t.Fatalf("offline Fable has fabricated cost: %+v", g)
			}
			if tc.name == "twenty_four" && (g.Label == nil || *g.Label != "Claude Fable 5.2" || g.CostUSD.String() != "0.0525" || portFeeValue(g.TotalCostUSD) != "0.0525") {
				t.Fatalf("priced Fable group changed name or exact amount: %+v", g)
			}
			for _, raw := range []string{aliasReviewFableKey, aliasReviewOfficial, aliasReviewBare} {
				rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &raw}, 5)
				var spellings []string
				for _, r := range rows {
					if r.Rollup != nil {
						t.Fatal("native-only model had a rollup row")
					}
					spellings = append(spellings, r.Model)
				}
				slices.Sort(spellings)
				if !slices.Equal(spellings, []string{aliasReviewOfficial, aliasReviewOfficial, aliasReviewBare, aliasReviewBare, aliasReviewBare}) {
					t.Errorf("drill %q lost original spellings: %v", raw, spellings)
				}
				if tc.channels != nil && aliasReviewCostSum(t, rows) != "0.0525" {
					t.Errorf("drill %q changed exact Fable cost", raw)
				}
			}
		})
	}
}

func aliasReviewWrite(t *testing.T, root string, events []history.EventWrite, rows ...history.DailyRollupWrite) {
	t.Helper()
	ctx := t.Context()
	db, err := history.OpenWithClock(ctx, filepath.Join(root, "data", "history.db"), func() time.Time { return time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, r := range rows {
		boundary := r.Day + "T12:00:00Z"
		out, err := db.ApplyRollupImport(ctx, []history.DailyRollupWrite{r}, history.KeepExisting, history.ImportRunRecord{
			LogicalSource: "ccs", SourcePath: "synthetic", SourceSchema: "test", StartedUTC: boundary, Status: "committed", ImportRevision: history.ImportRunRevisionSnapshotBoundary,
		}, nil)
		if err != nil || out.Rollups.Inserted != 1 {
			t.Fatalf("seeded rollup rejected: %+v / %v", out, err)
		}
	}
	if len(events) > 0 {
		out, err := db.WriteCollected(ctx, events, nil)
		if err != nil || out.Inserted != uint64(len(events)) {
			t.Fatalf("seeded events rejected: %+v / %v", out, err)
		}
	}
}

func aliasReviewWriteEvent(t *testing.T, i int, stamp, raw string, n uint64, project *string) history.EventWrite {
	t.Helper()
	at := aliasReviewStamp(t, stamp)
	sess := "s1"
	return history.EventWrite{EventKey: fmt.Sprintf("native|claude|/logs/b.jsonl|%d|fp", i), App: model.ClaudeCode, TS: at, ObservedAt: at,
		ModelRaw: raw, ModelIdentity: modelid.Parse(raw).IdentityKey(), SessionID: &sess, ProjectKey: project, Tokens: model.TokenCounts{Input: n}, Precedence: history.NativeLog}
}

func aliasReviewRollup(t *testing.T, day, raw, fee string, requests uint64, tokens model.TokenCounts) history.DailyRollupWrite {
	t.Helper()
	amount, err := decimal.ParseInput(fee)
	if err != nil {
		t.Fatal(err)
	}
	return history.DailyRollupWrite{LogicalSource: "ccs", Day: day, SourceTZ: "Asia/Shanghai", App: model.ClaudeCode, ProviderID: "p1", Model: raw,
		RequestCount: requests, Tokens: tokens, InputSemantics: 2, SourceCostUSD: &amount}
}

// model_alias_rollup_review.rs:472/538. Exact channel spellings group together.
// Import coverage remains independent of the statistics key.
func TestPortModelAliasReviewFableBoundariesAndBidirectionalCoverage(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	aliasReviewMD(t, root, aliasReviewChannels, true, true)
	var events []history.EventWrite
	raws := []string{"claude-fable-5-2:free", "claude-fable-5-2:thinking", "claude-fable-5-2:", "claude-fable-5-2-20261101", "zenmux/claude-fable-5-2", "claude-fable-5-3", aliasReviewBare}
	project := "C:/w/b"
	for i, r := range raws {
		events = append(events, aliasReviewWriteEvent(t, i, fmt.Sprintf("2026-11-10T09:0%d:00Z", i), r, 100, &project))
	}
	aliasReviewWrite(t, root, events)
	opt := aliasReviewOptions(root, aggregate.ByModel)
	s := portModelService(t, opt)
	_, groups := aliasReviewGroups(t, s, opt)
	if len(groups) != 6 || groups[aliasReviewFableKey].Requests != 2 {
		t.Fatalf("only the two exact Fable spellings should merge: %+v", groups)
	}
	for _, r := range raws[:6] {
		if r == "zenmux/claude-fable-5-2" {
			continue
		}
		if k := modelid.Parse(r).IdentityKey(); k == aliasReviewFableKey || groups[k].Requests != 1 {
			t.Errorf("%q separate group missing: %v", r, groups)
		}
	}
	for _, tc := range [][2]string{{aliasReviewBare, aliasReviewOfficial}, {aliasReviewOfficial, aliasReviewBare}} {
		t.Run(tc[0], func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			aliasReviewMD(t, root, aliasReviewChannels, true, false)
			events := []history.EventWrite{aliasReviewWriteEvent(t, 0, "2026-11-10T01:00:00Z", tc[0], 100, nil),
				aliasReviewWriteEvent(t, 1, "2026-11-10T13:00:00Z", tc[0], 200, nil)}
			aliasReviewWrite(t, root, events, aliasReviewRollup(t, "2026-11-10", tc[1], "1.5", 10, model.TokenCounts{Input: 1000}))
			opt := aliasReviewOptions(root, aggregate.ByModel)
			s := portModelService(t, opt)
			view, groups := aliasReviewGroups(t, s, opt)
			if len(groups) != 1 || view.Totals.Requests != 11 || view.Totals.Tokens.Input.String() != "1200" || portFeeValue(view.Totals.TotalCostUSD) != "1.5" {
				t.Fatalf("coverage duplicated requests or changed source fee: %+v", view.Totals)
			}
			key := aliasReviewFableKey
			rows := aliasReviewDrill(t, s, view, query.EventFilter{Model: &key}, 3)
			var covered, post, rollup bool
			for _, r := range rows {
				switch {
				case r.Rollup != nil:
					rollup = r.Rollup.Requests == 10
				case strings.HasPrefix(r.TS, "2026-11-10 09:"):
					covered = r.CoveredByRollup != nil && *r.CoveredByRollup == "2026-11-10"
				case strings.HasPrefix(r.TS, "2026-11-10 21:"):
					post = r.CoveredByRollup == nil
				}
			}
			if !covered || !post || !rollup {
				t.Fatalf("missing boundary/alias evidence: %+v", rows)
			}
		})
	}
}

// model_alias_rollup_review.rs:641/730/838. The project fallback deliberately
// includes daily rows, whose timestamp remains a day and whose IDs are empty.
func TestPortModelAliasReviewUnknownProjectAndOpusDayDrill(t *testing.T) {
	for _, tc := range []struct {
		name  string
		by    aggregate.GroupBy
		mixed bool
	}{
		{"unknown_project_only_rollups", aggregate.ByProject, false},
		{"unknown_project_mixed_native_and_rollup", aggregate.ByProject, true},
		{"opus_model_daily", aggregate.ByModel, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			aliasReviewMD(t, root, []string{"anthropic"}, false, true)
			old := aliasReviewRollup(t, "2026-05-28", aliasReviewOpus, "42.5", 223, model.TokenCounts{Input: 100_000_000, Output: 5_000_000, CacheWrite: 2_000_000, CacheRead: 3_000_000})
			fresh := aliasReviewRollup(t, "2026-05-29", aliasReviewOpus, "1.25", 11, model.TokenCounts{Input: 100_000, Output: 50_000, CacheWrite: 20_000, CacheRead: 28_123})
			var event []history.EventWrite
			key := "(未知)"
			if tc.by == aggregate.ByModel {
				key = "anthropic/claudeopus47"
			}
			project := "C:/w/a"
			requests, total, cost := uint64(234), "110198123", "43.75"
			if tc.mixed {
				event = []history.EventWrite{aliasReviewWriteEvent(t, 0, "2026-05-28T13:00:00Z", aliasReviewOpus, 200, nil),
					aliasReviewWriteEvent(t, 1, "2026-05-28T14:00:00Z", aliasReviewOpus, 300, &project)}
				requests, total, cost = 235, "110198323", "43.7506"
			}
			aliasReviewWrite(t, root, event, old, fresh)
			opt := aliasReviewOptions(root, tc.by)
			s := portModelService(t, opt)
			view, groups := aliasReviewGroups(t, s, opt)
			g, gotGroup := groups[key]
			if !gotGroup || len(groups) != (1+len(event)/2) || g.Requests != requests || g.Tokens.Total().String() != total || portFeeValue(g.TotalCostUSD) != cost {
				t.Fatalf("group %q did not conserve source and native rows: %+v", key, groups)
			}
			filter := query.EventFilter{Project: &key}
			if tc.by == aggregate.ByModel {
				filter = query.EventFilter{Model: &key}
			}
			rows := aliasReviewDrill(t, s, view, filter, uint64(2+len(event)/2))
			var days []string
			var drillRequests uint64
			var tokens model.BigTokenCounts
			for _, r := range rows {
				tokens = tokens.Add(model.BigTokenCounts{Input: r.Input, Output: r.Output, CacheWrite: r.CacheWrite, CacheRead: r.CacheRead})
				if r.Rollup == nil {
					if !tc.mixed || r.Project != "(未知)" || r.Input.String() != "200" || r.CoveredByRollup != nil {
						t.Fatalf("unowned native detail not independently retained: %+v", r)
					}
					drillRequests++
					continue
				}
				days = append(days, r.TS)
				drillRequests += r.Rollup.Requests
				want := old
				if r.TS == fresh.Day {
					want = fresh
				}
				if r.Project != "" || r.RecordID != "" || r.SessionID != "" || r.Rollup.Source != "ccs" || r.Rollup.Day != want.Day || r.Rollup.Requests != want.RequestCount ||
					r.Input.String() != fmt.Sprint(want.Tokens.Input) || r.Output.String() != fmt.Sprint(want.Tokens.Output) || r.CacheWrite.String() != fmt.Sprint(want.Tokens.CacheWrite) ||
					r.CacheRead.String() != fmt.Sprint(want.Tokens.CacheRead) || portFeeValue(r.CostUSD) != portFeeValue(want.SourceCostUSD) {
					t.Fatalf("daily row fabricated detail or changed source observations: %+v", r)
				}
			}
			sameTokens := tokens.Input.Cmp(g.Tokens.Input) == 0 && tokens.Output.Cmp(g.Tokens.Output) == 0 &&
				tokens.CacheWrite.Cmp(g.Tokens.CacheWrite) == 0 && tokens.CacheRead.Cmp(g.Tokens.CacheRead) == 0
			if !slices.Equal(days, []string{"2026-05-29", "2026-05-28"}) || drillRequests != g.Requests || !sameTokens || aliasReviewCostSum(t, rows) != cost {
				t.Errorf("summary/drill mismatch days=%v count=%d tokens=%+v fee=%s", days, drillRequests, tokens, aliasReviewCostSum(t, rows))
			}
			if tc.mixed {
				if groups[project].Requests != 1 {
					t.Fatalf("named project lost: %+v", groups)
				}
				named := aliasReviewDrill(t, s, view, query.EventFilter{Project: &project}, 1)[0]
				if named.Rollup != nil || named.Project != project || named.Input.String() != "300" {
					t.Fatalf("concrete project leaked unowned or rollup row: %+v", named)
				}
			}
		})
	}
}
