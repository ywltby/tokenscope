package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const portClaudeTariff = `[[model]]
prefix = "claude-sonnet-4-5"
input = 3.0
output = 15.0
cache_write = 3.75
cache_read = 0.3
`

const portCodexTariffs = `[[model]]
prefix = "gpt-5.6"
input = 4.0
output = 20.0
cache_write = 5.0
cache_read = 0.4

[[model]]
prefix = "gpt-5.5"
input = 5.0
output = 30.0
cache_write = 0.0
cache_read = 0.5

[[model]]
prefix = "gpt-5.4"
input = 2.5
output = 15.0
cache_write = 0.0
cache_read = 0.25
`

func portPinnedSources(t *testing.T, tariffs string, apps ...model.AgentKind) (*report.Service, report.SummaryOptions) {
	t.Helper()
	root := testutil.RecycledTempDir(t)
	input := filepath.Join(root, "agents")
	cloneGoldenInputs(t, filepath.Join(goldenRepo(t), "testdata", "core-parity", "basic"), input)
	data := filepath.Join(root, "owned")
	portWrite(t, filepath.Join(data, "pricing.toml"), tariffs)
	plans := []report.SourcePlan{}
	for _, a := range apps {
		dir := "claude"
		if a == model.Codex {
			dir = "codex"
		}
		plans = append(plans, report.SourcePlan{Agent: a, Root: filepath.Join(input, dir)})
	}
	now := time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)
	s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return now }})
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	opts := portReportOptions(data, plans)
	zone := "Asia/Shanghai"
	opts.Timezone, opts.AsOf = &zone, now
	if len(apps) == 1 {
		opts.Agent = &apps[0]
	}
	return s, opts
}

func portPinnedGroupView(t *testing.T, s *report.Service, opt report.SummaryOptions, by aggregate.GroupBy) report.SummaryReport {
	t.Helper()
	opt.By = by
	r, err := s.Summary(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func portLabels(groups []aggregate.Group) (keys, labels []string) {
	for _, g := range groups {
		keys = append(keys, g.Key)
		label := ""
		if g.Label != nil {
			label = *g.Label
		}
		labels = append(labels, label)
	}
	return keys, labels
}

func TestPortPinnedClaudePipelineDimensions(t *testing.T) {
	s, o := portPinnedSources(t, portClaudeTariff, model.ClaudeCode)
	r := portPinnedGroupView(t, s, o, aggregate.ByDay)
	if r.Timezone != "Asia/Shanghai" || len(r.Groups) != 3 || len(r.Sources) != 1 || r.Sources[0].Agent != model.ClaudeCode {
		t.Fatalf("Claude day shape: %+v", r)
	}
	d1, d2, all := r.Groups[0], r.Groups[1], r.Totals
	portAssertBuckets(t, d1.Tokens, model.TokenCounts{Input: 1000, Output: 200, CacheWrite: 5000, CacheRead: 10000})
	if d1.Key != "2026-07-17" || d1.Requests != 1 || d1.CostUSD.String() != "0.02775" || d1.UnknownPricing {
		t.Fatalf("Claude day 1: %+v", d1)
	}
	if d2.Key != "2026-07-18" || d2.Requests != 3 || d2.Tokens.Input.String() != "1199" || d2.Tokens.Output.String() != "1149" ||
		d2.CostUSD.String() != "0.019782" || !d2.UnknownPricing ||
		d2.UnknownTokens.Input.String() != "100" || d2.UnknownTokens.Output.String() != "50" {
		t.Fatalf("Claude day 2: %+v", d2)
	}
	if all.Requests != 4 || all.CostUSD.String() != "0.047532" || all.UnknownTokens.Input.String() != "100" {
		t.Fatalf("Claude totals: %+v", all)
	}
	portAssertBuckets(t, all.Tokens, model.TokenCounts{Input: 2199, Output: 1349, CacheWrite: 5000, CacheRead: 10000})
	st := r.Sources[0].Stats
	if st.FilesScanned != 2 || st.LinesSeen != 11 || st.Events != 4 || st.DuplicatesDropped != 2 || st.BadLines != 3 || st.SkippedSidechain != 0 || st.SkippedSynthetic != 1 || len(r.Warnings) != 0 {
		t.Fatalf("Claude report counters: %+v %v", st, r.Warnings)
	}
	m := portPinnedGroupView(t, s, o, aggregate.ByModel)
	ids, names := portLabels(m.Groups)
	if !slices.Equal(ids, []string{"anthropic/claudesonnet4520250929", "tencent/hy3", "合计"}) ||
		!slices.Equal(names, []string{"Claude Sonnet 4.5", "Hy3", ""}) ||
		m.Groups[0].Requests != 3 || m.Groups[0].Tokens.Input.String() != "2099" || !m.Groups[1].UnknownPricing {
		t.Fatalf("Claude model table: %v %v %+v", ids, names, m.Groups)
	}
	p := portPinnedGroupView(t, s, o, aggregate.ByProject)
	ids, _ = portLabels(p.Groups)
	if !slices.Equal(ids, []string{"proj-alpha", "proj-beta", "合计"}) || p.Groups[0].Requests != 2 || p.Groups[1].Requests != 2 {
		t.Fatalf("Claude project table: %+v", p.Groups)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		TZ     string `json:"timezone"`
		Groups []struct {
			Key    string `json:"key"`
			Tokens struct {
				Input int `json:"input"`
			} `json:"tokens"`
		} `json:"groups"`
		Totals struct {
			Requests int `json:"requests"`
		} `json:"totals"`
		Sources []report.SourceReport `json:"sources"`
	}
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.TZ != oTZ(o) || len(wire.Groups) != 3 || wire.Groups[0].Key != "2026-07-17" ||
		wire.Groups[0].Tokens.Input != 1000 || wire.Groups[2].Key != "合计" || wire.Totals.Requests != 4 ||
		len(wire.Sources) != 1 || wire.Sources[0].Agent != model.ClaudeCode || wire.Sources[0].Stats != st {
		t.Fatalf("Claude golden wire: %s", raw)
	}
}

func oTZ(opt report.SummaryOptions) string { return *opt.Timezone }

func TestPortPinnedCodexPipelineDimensionsAndMixedAgents(t *testing.T) {
	s, o := portPinnedSources(t, portCodexTariffs, model.Codex)
	r := portPinnedGroupView(t, s, o, aggregate.ByDay)
	if r.By != aggregate.ByDay || len(r.Sources) != 1 || r.Sources[0].Agent != model.Codex || len(r.Groups) != 3 {
		t.Fatalf("Codex day shape: %+v", r)
	}
	d1, d2 := r.Groups[0], r.Groups[1]
	portAssertBuckets(t, d1.Tokens, model.TokenCounts{Input: 750, Output: 100, CacheWrite: 50, CacheRead: 200})
	if d1.Key != "2026-07-17" || d1.Requests != 1 || d1.CostUSD.String() != "0.00533" || d1.UnknownPricing ||
		d2.Key != "2026-07-18" || d2.Requests != 4 || d2.Tokens.Input.String() != "96" || d2.Tokens.Output.String() != "59" ||
		d2.CostUSD.String() != "0.001235" || r.Totals.Requests != 5 || r.Totals.CostUSD.String() != "0.006565" {
		t.Fatalf("Codex days: %+v %+v %+v", d1, d2, r.Totals)
	}
	for _, g := range r.Groups {
		if len(g.Agents) != 0 {
			t.Fatalf("single source annotations must be absent: %v", g.Agents)
		}
	}
	m := portPinnedGroupView(t, s, o, aggregate.ByModel)
	ids, names := portLabels(m.Groups)
	if !slices.Equal(ids, []string{"openai/gpt54", "openai/gpt55", "openai/gpt56sol", "合计"}) ||
		!slices.Equal(names, []string{"GPT-5.4", "GPT-5.5", "GPT-5.6 Sol", ""}) ||
		m.Groups[2].Requests != 3 || m.Groups[2].Tokens.Input.String() != "761" || m.Groups[2].Tokens.CacheRead.String() != "200" {
		t.Fatalf("Codex model table: %v %v %+v", ids, names, m.Groups)
	}
	a := portPinnedGroupView(t, s, o, aggregate.ByAgent)
	if a.Groups[0].Key != "codex" || a.Groups[0].Requests != 5 {
		t.Fatalf("Codex agent table: %+v", a.Groups)
	}
	s, o = portPinnedSources(t, portCodexTariffs, model.ClaudeCode, model.Codex)
	a = portPinnedGroupView(t, s, o, aggregate.ByAgent)
	if len(a.Sources) != 2 || len(a.Groups) != 3 || a.Groups[0].Key != "claude-code" || a.Groups[0].Requests != 4 || a.Groups[1].Key != "codex" || a.Groups[1].Requests != 5 ||
		a.Totals.Requests != 9 || !slices.Equal(a.Totals.Agents, []string{"claude-code", "codex"}) {
		t.Fatalf("joint applications: %+v", a)
	}
	b := portPinnedGroupView(t, s, o, aggregate.ByDay)
	if len(b.Groups) != 3 || b.Groups[0].Key != "2026-07-17" || b.Groups[0].Requests != 2 || b.Groups[1].Requests != 7 ||
		!slices.Equal(b.Groups[0].Agents, []string{"claude-code", "codex"}) {
		t.Fatalf("joint days: %+v", b)
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Sources []json.RawMessage `json:"sources"`
		Groups  []struct {
			Agents []string `json:"agents"`
		} `json:"groups"`
	}
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Sources) != 2 || !slices.Equal(wire.Groups[0].Agents, []string{"claude-code", "codex"}) {
		t.Fatal(fmt.Sprintf("multi-app wire lost exact annotations: %s", raw))
	}
}
