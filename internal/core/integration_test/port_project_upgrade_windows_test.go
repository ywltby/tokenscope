//go:build acceptance && windows

package integration_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const portProjectUpgradeMode = "TOKENSCOPE_TEST_PORT_PROJECT_UPGRADE"

func TestPortProjectIdentityAcceptanceUpgrade(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	if err := os.Mkdir(filepath.Join(root, "cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	var claude, codex strings.Builder
	codex.WriteString(`{"timestamp":"2026-08-01T12:00:00Z","type":"session_meta","payload":{"id":"x","session_id":"x","cwd":"C:/work/alpha"}}
{"timestamp":"2026-08-01T12:01:00Z","type":"turn_context","payload":{"model":"gpt-5.6-sol","cwd":"C:/work/alpha"}}
`)
	for i := range 3 {
		fmt.Fprintf(&claude, `{"type":"assistant","timestamp":"2026-08-01T10:0%d:00Z","sessionId":"c1","cwd":"C:\\work\\alpha","message":{"id":"c-m%d","model":"claude-sonnet-4-5","usage":{"input_tokens":100,"output_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`+"\n", i, i+1)
		in, out := 50*(i+1), 5*(i+1)
		fmt.Fprintf(&codex, `{"timestamp":"2026-08-01T12:1%d:00Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":%d,"output_tokens":%d,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":%d}}}}`+"\n", i, in, out, in+out)
	}
	portWrite(t, filepath.Join(root, "sources", "claude", "alpha", "s.jsonl"), claude.String())
	portWrite(t, filepath.Join(root, "sources", "codex", "2026", "08", "01", "rollout-a.jsonl"), codex.String())
	for _, name := range []string{"TOKENSCOPE_ACCEPTANCE_ROOT", "TOKENSCOPE_ACCEPTANCE_PRICING_BASE", "TOKENSCOPE_ACCEPTANCE_OPENER", portProjectUpgradeMode} {
		unsetPortTestEnv(t, name)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run", "^TestPortProjectIdentityUpgradeChild$", "-test.v")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), portProjectUpgradeMode+"=1", "TOKENSCOPE_ACCEPTANCE_ROOT="+root)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("project acceptance child: %v\n%s", err, b)
	}
}

func TestPortProjectIdentityUpgradeChild(t *testing.T) {
	if os.Getenv(portProjectUpgradeMode) != "1" {
		t.Skip("the parent sets a synthetic isolated root")
	}
	root := os.Getenv("TOKENSCOPE_ACCEPTANCE_ROOT")
	cfg, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	if err := acceptance.BootstrapTrace(cfg); err != nil {
		t.Fatal(err)
	}
	const project = "C:/work/alpha"
	ctx := t.Context()
	s := portService(t)
	o := portReportOptions(filepath.Join(root, "cache"), []report.SourcePlan{
		{Agent: model.ClaudeCode, Root: filepath.Join(root, "sources", "claude")},
		{Agent: model.Codex, Root: filepath.Join(root, "sources", "codex")},
	})
	zone := "Asia/Shanghai"
	o.By, o.Timezone, o.AcceptanceRoot = aggregate.ByProject, &zone, root
	o.AsOf = time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)
	inspect := func() (aggregate.Group, []query.EventRow) {
		t.Helper()
		h, err := s.QueryBegin(ctx, o, false)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Release(h.QueryID)
		sum, err := s.QuerySummary(ctx, h.QueryID)
		if err != nil || len(sum.Groups) != 2 || sum.Totals.Requests != 6 || sum.Totals.Tokens.Input.String() != "600" ||
			sum.Totals.Tokens.Output.String() != "60" || sum.Totals.CostUSD.String() != "0" ||
			!sum.Totals.UnknownPricing || sum.Totals.UnknownTokens.Input.String() != "600" || sum.Totals.UnknownTokens.Output.String() != "60" {
			t.Fatalf("upgrade totals=%+v groups=%+v %v", sum.Totals, sum.Groups, err)
		}
		g := sum.Groups[0]
		apps := slices.Clone(g.Agents)
		slices.Sort(apps)
		if g.Key != project || g.Label == nil || *g.Label != "alpha" || g.Requests != 6 || !slices.Equal(apps, []string{"claude-code", "codex"}) {
			t.Fatalf("project aggregation: %+v", g)
		}
		p, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{Project: &g.Key})
		if err != nil || p.Total != 6 || len(p.Rows) != 6 {
			t.Fatalf("upgrade drill %+v %v", p, err)
		}
		appCounts := make(map[model.AgentKind]int)
		for i := range p.Rows {
			r := &p.Rows[i]
			if r.Project != project || r.EventCWD == nil || *r.EventCWD != project || r.SessionInitialCWD == nil || *r.SessionInitialCWD != project {
				t.Fatalf("per-event persisted project evidence %+v", r)
			}
			appCounts[r.Agent]++
			r.Cursor = "" // different frozen query IDs; all durable row values compared unchanged
		}
		if appCounts[model.ClaudeCode] != 3 || appCounts[model.Codex] != 3 {
			t.Fatalf("incomplete cross-agent drill %v", appCounts)
		}
		return sum.Totals, p.Rows
	}
	first, firstRows := inspect()
	before, err := s.CacheStats(ctx, o)
	if err != nil || before.Events != 6 {
		t.Fatalf("first collection must persist six facts %+v %v", before, err)
	}
	if after, err := s.RebuildCache(ctx, o); err != nil || after.Events != before.Events {
		t.Fatalf("fingerprint rebuild removed or duplicated facts %+v %v", after, err)
	}
	for _, phase := range []string{"rescanned", "warm"} {
		total, rows := inspect()
		if !reflect.DeepEqual(total, first) || !reflect.DeepEqual(rows, firstRows) {
			t.Fatalf("%s totals/rows changed: %+v %+v", phase, total, rows)
		}
	}
}
