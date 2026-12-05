//go:build acceptance && windows

package integration_test

import (
	"bufio"
	"encoding/json"

	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const nativeProjectChild = "TOKENSCOPE_TEST_PORT_ATTRIBUTION_CHILD"
const nativeProjectKey = "C:/acceptance/workspace/tokenscope"
const nativeBeeKey = "C:/acceptance/workspace/bee"

func TestPortNativeAcceptanceProjectAttributionAndTraceRestart(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	outside := testutil.RecycledTempDir(t)
	outsideSrc := filepath.Join(outside, "session.jsonl")
	portWrite(t, outsideSrc, portClaudeLine("outside", 999, "C:/outside-sentinel"))
	hostileBefore := evidenceTree(t, outside)
	c := filepath.Join(root, "sources", "claude", "projects", "-acceptance-workspace-tokenscope", "fixture.jsonl")
	portWrite(t, c, `{"type":"assistant","sessionId":"accept-claude","timestamp":"2026-07-11T02:00:00Z","cwd":"C:/acceptance/workspace/tokenscope","message":{"id":"main","model":"claude-sonnet-4-5","usage":{"input_tokens":10,"output_tokens":1}}}
{"type":"assistant","sessionId":"accept-claude","timestamp":"2026-07-11T02:00:01Z","cwd":"C:/acceptance/workspace/tokenscope/src","message":{"id":"inside","model":"claude-sonnet-4-5","usage":{"input_tokens":20,"output_tokens":1}}}
{"type":"assistant","sessionId":"accept-claude","timestamp":"2026-07-11T02:00:02Z","cwd":"C:/acceptance/workspace/bee","message":{"id":"switch","model":"claude-sonnet-4-5","usage":{"input_tokens":30,"output_tokens":1}}}
{"type":"assistant","sessionId":"accept-claude","timestamp":"2026-07-11T02:00:03Z","cwd":"C:/acceptance/workspace/bee/123","message":{"id":"inside-bee","model":"claude-sonnet-4-5","usage":{"input_tokens":40,"output_tokens":1}}}
`)
	x := filepath.Join(root, "sources", "codex", "sessions", "2026", "07", "11", "rollout-synthetic.jsonl")
	portWrite(t, x, `{"type":"session_meta","timestamp":"2026-07-11T09:00:00Z","payload":{"id":"accept-codex","cwd":"file:///C:/acceptance/workspace/tokenscope"}}
{"type":"turn_context","timestamp":"2026-07-11T09:00:01Z","payload":{"model":"gpt-5.6-sol"}}
{"type":"event_msg","timestamp":"2026-07-11T09:00:02Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":50,"output_tokens":1,"total_tokens":51}}}}
`)
	data := filepath.Join(root, "tokenscope")
	portWrite(t, filepath.Join(data, "pricing.toml"), portClaudeTariff+portCodexTariffs)
	for _, name := range []string{"TOKENSCOPE_ACCEPTANCE_ROOT", "TOKENSCOPE_ACCEPTANCE_PRICING_BASE", "TOKENSCOPE_ACCEPTANCE_OPENER",
		"CODEX_HOME", "CLAUDE_CONFIG_DIR", nativeProjectChild} {
		unsetPortTestEnv(t, name)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		cmd := exec.CommandContext(t.Context(), exe, "-test.run", "^TestPortNativeAcceptanceAttributionChild$", "-test.v")
		cmd.Env = append(os.Environ(), nativeProjectChild+"=1", "TOKENSCOPE_ACCEPTANCE_ROOT="+root,
			"CODEX_HOME="+outside, "CLAUDE_CONFIG_DIR="+outside)
		cmd.Dir = root
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child: %v\n%s", err, b)
		}
	}
	if after := evidenceTree(t, outside); !sameHashes(hostileBefore, after) {
		t.Fatalf("outside sentinel directory touched: %v -> %v", hostileBefore, after)
	}
	f, err := os.Open(filepath.Join(root, "acceptance-trace.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	seq, ms, checks := uint64(0), uint64(0), 0
	for sc.Scan() {
		var ev struct {
			Seq   uint64 `json:"seq"`
			MS    uint64 `json:"monotonic_ms"`
			Path  string `json:"path"`
			Event string `json:"event"`
		}
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Seq != seq+1 || ev.MS < ms {
			t.Fatalf("cross-process trace order %+v after seq=%d time=%d", ev, seq, ms)
		}
		if ev.Path != "" {
			rel, err := filepath.Rel(root, ev.Path)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				t.Fatalf("escaped trace path %+v: %v", ev, err)
			}
		}
		seq, ms = ev.Seq, ev.MS
		if ev.Event == "attribution_port_completed" {
			checks++
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if checks != 2 || seq < 7 {
		t.Fatalf("expected real IO trace from both children, checks=%d sequence=%d", checks, seq)
	}
}

func unsetPortTestEnv(t *testing.T, name string) {
	t.Helper()
	old, exists := os.LookupEnv(name)
	if !exists {
		return
	}
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Setenv(name, old); err != nil {
			t.Error(err)
		}
	})
}

func TestPortNativeAcceptanceAttributionChild(t *testing.T) {
	if os.Getenv(nativeProjectChild) != "1" {
		t.Skip("parent starts the isolated proof twice")
	}
	if path, err := ccsimport.DefaultSourcePath(); err == nil || path != "" {
		t.Fatalf("acceptance CCS default resolved before validated bootstrap: %q, %v", path, err)
	}
	root := os.Getenv("TOKENSCOPE_ACCEPTANCE_ROOT")
	cfg, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	if err := acceptance.BootstrapTrace(cfg); err != nil {
		t.Fatal(err)
	}
	if got, err := ccsimport.DefaultSourcePath(); err != nil || got != filepath.Join(cfg.Root, "sources", "cc-switch", "cc-switch.db") {
		t.Fatalf("acceptance CCS default = %q, %v", got, err)
	} else if _, err := os.Lstat(got); !os.IsNotExist(err) {
		t.Fatalf("path derivation created a source: %v", err)
	}
	at := time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC)
	service := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return at }})
	defer func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	}()
	d := discovery.ContextForAcceptance(cfg.Root, discovery.CaptureStartupEnv())
	set := settings.Default()
	set.Sources.WorkBuddy = &settings.SourceConfig{}
	set.Sources.WorkBuddyAI = &settings.SourceConfig{}
	set.Sources.AntigravityCLI = &settings.SourceConfig{}
	o := portReportOptions(filepath.Join(cfg.Root, "tokenscope"), nil)
	o.Discovery, o.Settings, o.AsOf, o.By = &d, set, at, aggregate.ByProject
	h, err := service.QueryBegin(t.Context(), o, true)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Release(h.QueryID)
	got, err := service.QuerySummary(t.Context(), h.QueryID)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]aggregate.Group{}
	for _, g := range got.Groups {
		m[g.Key] = g
	}
	merged, switched := m[nativeProjectKey], m[nativeBeeKey]
	mergedApps := slices.Clone(merged.Agents)
	slices.Sort(mergedApps)
	if len(m) != 3 || got.Totals.Requests != 5 || got.Totals.Tokens.Input.String() != "150" ||
		merged.Requests != 3 || merged.Label == nil || *merged.Label != "tokenscope" ||
		!slices.Equal(mergedApps, []string{"claude-code", "codex"}) || switched.Requests != 2 ||
		!slices.Equal(switched.Agents, []string{"claude-code"}) {
		t.Fatalf("main/child CWD attribution %+v", m)
	}
	page, err := service.QueryEvents(t.Context(), h.QueryID, query.EventFilter{Project: &merged.Key})
	if err != nil || page.Total != 3 || len(page.Rows) != 3 {
		t.Fatalf("attribution drill %+v %v", page, err)
	}
	for _, r := range page.Rows {
		if r.Project != nativeProjectKey || (r.Agent != model.Codex && r.Agent != model.ClaudeCode) {
			t.Fatalf("foreign or retroactively reassigned project row %+v", r)
		}
	}
	if err := acceptance.Record("attribution_port_completed", nil); err != nil {
		t.Fatal(err)
	}
}
