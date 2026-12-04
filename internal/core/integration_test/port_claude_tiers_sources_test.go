package integration_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/claude"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const tierFixtureTariffs = `[[model]]
prefix = "external/opus-tiers"
input = 1.0
output = 2.0
cache_write = 3.0
cache_read = 0.1
cache_write_5m = 3.75
cache_write_1h = 6.0

[[model]]
prefix = "external/opus-nodrive"
input = 1.0
output = 2.0
cache_write = 1.5
cache_read = 0.1
`

// n18_e2e_tiers.rs: exercise all three raw JSONL-to-persisted-drill
// branches. An estimated split is not an unknown amount or an exact split.
func TestPortClaudeTieredCostsFromLogToDrill(t *testing.T) {
	type line struct {
		kind                  pricing.CostLineKind
		tokens, price, amount string
	}
	for _, c := range []struct {
		name, model, creation, total string
		known, complete, estimated   bool
		writes                       []line
	}{
		{"known", "external/opus-tiers", `{"ephemeral_5m_input_tokens":1000000,"ephemeral_1h_input_tokens":1000000}`, "9.8012", true, true, false,
			[]line{{"cache_write_5m", "1000000", "3.75", "3.75"}, {"cache_write_1h", "1000000", "6", "6"}}},
		{"estimated", "external/opus-tiers", "{}", "6.0512", false, false, true, []line{{"cache_write", "2000000", "3", "6"}}},
		{"legacy-no-tiers", "external/opus-nodrive", "{}", "3.0512", false, true, false, []line{{"cache_write", "2000000", "1.5", "3"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			data, source := filepath.Join(root, "owned"), filepath.Join(root, "projects")
			portWrite(t, filepath.Join(data, "pricing.toml"), tierFixtureTariffs)
			portWrite(t, filepath.Join(source, "synthetic", "fixture.jsonl"), fmt.Sprintf(`{"type":"assistant","sessionId":"synthetic-tier-session","timestamp":"2026-10-06T01:00:00Z","cwd":"C:/synthetic/tiers","message":{"id":"m-n18","model":%q,"usage":{"input_tokens":1000,"output_tokens":100,"cache_creation_input_tokens":2000000,"cache_read_input_tokens":500000,"cache_creation":%s}}}`, c.model, c.creation)+"\n")
			now := time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC)
			s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return now }})
			defer s.Close()
			opt := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: source}})
			opt.AsOf = now
			h, err := s.QueryBegin(t.Context(), opt, true)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Release(h.QueryID)
			sum, err := s.QuerySummary(t.Context(), h.QueryID)
			if err != nil || sum.Totals.Requests != 1 || sum.Totals.CostUSD.String() != c.total {
				t.Fatalf("summary %+v: %v", sum.Totals, err)
			}
			p, err := s.QueryEvents(t.Context(), h.QueryID, query.EventFilter{})
			if err != nil || p.Total != 1 || len(p.Rows) != 1 {
				t.Fatalf("detail %+v: %v", p, err)
			}
			r := p.Rows[0]
			if r.CacheWrite.String() != "2000000" || r.CostUSD == nil || r.CostUSD.String() != c.total {
				t.Fatalf("persisted row charge: %+v", r)
			}
			if c.known {
				if r.CacheWrite5m == nil || r.CacheWrite1h == nil || r.CacheWrite5m.String() != "1000000" || r.CacheWrite1h.String() != "1000000" {
					t.Fatalf("known split not persisted: %+v", r)
				}
			} else if r.CacheWrite5m != nil || r.CacheWrite1h != nil {
				t.Fatalf("unknown split invented: %+v", r)
			}
			bd := r.CostBreakdown
			if bd == nil || bd.Complete != c.complete || bd.CacheWriteSplitEstimated != c.estimated || bd.Unknown.CacheWrite != 0 {
				t.Fatalf("dictated split quote flags: %+v", bd)
			}
			var writes []line
			for _, l := range bd.Lines {
				if l.Kind != "cache_write" && l.Kind != "cache_write_5m" && l.Kind != "cache_write_1h" {
					continue
				}
				if l.UnitPrice == nil || !l.Priced {
					t.Fatalf("write priced=%t price=%v", l.Priced, l.UnitPrice)
				}
				writes = append(writes, line{l.Kind, l.Tokens.String(), l.UnitPrice.String(), l.Subtotal.String()})
			}
			if !slices.Equal(writes, c.writes) {
				t.Fatalf("write rows=%+v, want %+v", writes, c.writes)
			}
		})
	}
}

// all_usage_sources.rs: policy-sensitive side-chain usage and same-request
// archive updates cross the real parser, collector, persistent DB and report.
func TestPortAllUsageSourcesSidechainAndArchive(t *testing.T) {
	mk := func(id, ts string, in, out int, side bool) string {
		return fmt.Sprintf(`{"type":"assistant","sessionId":"s1","timestamp":%q,"isSidechain":%t,"message":{"id":%q,"model":"synthetic-model","usage":{"input_tokens":%d,"output_tokens":%d}}}`, ts, side, id, in, out) + "\n"
	}
	for _, side := range []bool{true, false} {
		t.Run(fmt.Sprintf("sidechain_%t", side), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			src, data := filepath.Join(root, "projects"), filepath.Join(root, "owned")
			var lines string
			if side {
				lines = `{"type":"user","sessionId":"s1","timestamp":"2026-07-17T08:00:00Z","cwd":"/work/main"}` + "\n" +
					mk("m1", "2026-07-17T08:00:01Z", 10, 5, false) +
					mk("m2", "2026-07-17T08:00:02Z", 100, 50, true) +
					mk("m3", "2026-07-17T08:00:03Z", 1, 1, false)
			} else {
				lines = mk("m1", "2026-07-17T08:00:01Z", 10, 5, false) + mk("m2", "2026-07-17T08:00:02Z", 7, 3, false)
				portWrite(t, filepath.Join(src, "p-archive", "copy.jsonl"), mk("m1", "2026-07-17T08:00:09Z", 40, 20, false))
			}
			p := filepath.Join(src, "p", "session.jsonl")
			portWrite(t, p, lines)
			walk := claude.Discover(src, nil, "")
			rawCount := 0
			for _, f := range walk.Files {
				parse, err := claude.Parse(strings.NewReader(string(goldenRead(t, f))), f, src, nil)
				if err != nil || parse.Stats.SkippedSidechain != 0 {
					t.Fatalf("parser %+v %v", parse.Stats, err)
				}
				rawCount += len(parse.Events)
				if side {
					for _, e := range parse.Events {
						if e.Project != "/work/main" {
							t.Fatalf("sidechain project %+v", e)
						}
					}
				}
			}
			if rawCount != 3 {
				t.Fatalf("raw observation count = %d", rawCount)
			}
			o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}})
			s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return portFrozenClock }})
			defer s.Close()
			r, err := s.Summary(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			if side {
				if r.Totals.Requests != 3 || r.Totals.Tokens.Total().String() != "167" {
					t.Fatalf("sidechain summary %+v", r.Totals)
				}
				portAssertBuckets(t, r.Totals.Tokens, model.TokenCounts{Input: 111, Output: 56})
			} else {
				if r.Totals.Requests != 2 || r.Totals.Tokens.Total().String() != "70" {
					t.Fatalf("archive summary %+v", r.Totals)
				}
			}
			o.By = aggregate.ByProject
			by, _ := s.Summary(context.Background(), o)
			if side && (len(by.Groups) != 2 || by.Groups[0].Key != "/work/main") {
				t.Fatalf("sidechain grouping %+v", by.Groups)
			}
		})
	}
}
