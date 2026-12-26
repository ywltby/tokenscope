//go:build acceptance && windows

package integration_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/logging"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const closureMode = "TOKENSCOPE_TEST_PORT_ACCEPTANCE_CLOSURE"

func TestPortAcceptanceClosureLocalPriceAndExplicitCCSIO(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	var md, router, unexpected, proxied atomic.Int32
	prices := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case modelsdev.Endpoint:
			md.Add(1)
			fmt.Fprint(w, `{"anthropic":{"models":{"claude-opus-5.5":{"name":"Synthetic Opus","cost":{"input":5,"output":25,"cache_read":0.5,"cache_write":6.25}}}}}`)
		case openrouter.Endpoint:
			router.Add(1)
			fmt.Fprint(w, `{"data":[{"id":"anthropic/claude-opus-5.5","name":"Synthetic Opus","pricing":{"prompt":"0.000005","completion":"0.000025","input_cache_read":"0.0000005"}}]}`)
		default:
			unexpected.Add(1)
			http.NotFound(w, req)
		}
	}))
	defer prices.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied.Add(1)
		http.Error(w, "not a forwarding proxy", http.StatusForbidden)
	}))
	defer proxy.Close()
	runClosureChild(t, root, "pricing", prices.URL, proxy.URL)
	if md.Load() != 1 || router.Load() != 1 || unexpected.Load() != 0 || proxied.Load() != 0 {
		t.Fatalf("actual requests: modelsdev=%d openrouter=%d unexpected=%d proxy=%d", md.Load(), router.Load(), unexpected.Load(), proxied.Load())
	}
	counts := map[string]int{}
	for _, e := range closureTrace(t, root) {
		counts[e.Event]++
	}
	for _, name := range []string{"collect_round_start", "source_root_read", "history_open", "ccs_open", "settings_write"} {
		if counts[name] != 1 {
			t.Fatalf("missing or repeated real IO %q: %v", name, counts)
		}
	}
	if counts["pricing_fetch"] != 2 {
		t.Fatalf("actual pricing IO trace count: %v", counts)
	}
}

func TestPortAcceptanceClosureRejectsUnterminatedTraceBeforeAppend(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	filename := filepath.Join(root, "acceptance-trace.jsonl")
	const prior = `{"seq":1,"monotonic_ms":0,"utc":"2026-10-22T00:00:00Z","event":"business_ready"}`
	portWrite(t, filename, prior)
	runClosureChild(t, root, "unterminated", "", "")
	got, err := os.ReadFile(filename)
	if err != nil || string(got) != prior {
		t.Fatalf("bad trace was changed: %s %v", got, err)
	}
}

func TestPortNativeAcceptanceDefaultPathsAndNoRealFallback(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	out := testutil.RecycledTempDir(t)
	portWrite(t, filepath.Join(out, "sessions", "rollout-do-not-probe.jsonl"), `{"type":"sentinel"}`)
	outsideDB := filepath.Join(out, "zcode-do-not-probe.sqlite")
	portWrite(t, outsideDB, "external synthetic sentinel")
	outsideMiMo := filepath.Join(out, "data", "mimocode.db")
	portWrite(t, outsideMiMo, "external synthetic MiMo sentinel")
	before := evidenceTree(t, out)
	t.Setenv("CODEX_HOME", out)
	t.Setenv("DSH_HOME", out)
	t.Setenv("CLAUDE_CONFIG_DIR", out)
	t.Setenv("ZCODE_SESSION_DB_PATH", outsideDB)
	t.Setenv("MIMOCODE_HOME", out)
	t.Setenv("XDG_DATA_HOME", out)
	t.Setenv("MIMOCODE_DB", outsideMiMo)
	t.Setenv("USERPROFILE", out)
	runClosureChild(t, root, "defaults", "", "")
	if !sameHashes(before, evidenceTree(t, out)) {
		t.Fatal("acceptance touched external synthetic profile")
	}
	trace := closureTrace(t, root)
	for _, e := range []struct{ event, name string }{
		{"settings_write", filepath.Join("tokenscope", "settings.toml")}, {"history_open", filepath.Join("tokenscope", "history.db")},
		{"source_root_read", filepath.Join("sources", "antigravity-cli")},
		{"source_file_read", filepath.Join("sources", "zcode", "cli", "db", "db.sqlite")},
		{"source_file_read", filepath.Join("sources", "mimocode", "mimocode.db")},
	} {
		if !slices.ContainsFunc(trace, func(r closureRecord) bool { return r.Event == e.event && r.Path == filepath.Join(root, e.name) }) {
			t.Fatalf("no in-root trace for %s %s: %+v", e.event, e.name, trace)
		}
	}
	for _, name := range []string{"settings.toml", "history.db", "pricing-index.json", "view-cache.json", "logs"} {
		if _, err := os.Stat(filepath.Join(root, "tokenscope", name)); err != nil {
			t.Fatalf("missing isolated product %s: %v", name, err)
		}
	}
}

func runClosureChild(t *testing.T, root, mode, base, proxy string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run", "^TestPortAcceptanceClosureChild$", "-test.v")
	cmd.Dir = root
	exclude := []string{closureMode, "TOKENSCOPE_ACCEPTANCE_ROOT", "TOKENSCOPE_ACCEPTANCE_PRICING_BASE", "TOKENSCOPE_ACCEPTANCE_OPENER", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"}
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		keep := true
		for _, excluded := range exclude {
			if strings.EqualFold(key, excluded) {
				keep = false
				break
			}
		}
		if keep {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, closureMode+"="+mode, "TOKENSCOPE_ACCEPTANCE_ROOT="+root,
		"TOKENSCOPE_ACCEPTANCE_OPENER=record")
	if base != "" {
		cmd.Env = append(cmd.Env, "TOKENSCOPE_ACCEPTANCE_PRICING_BASE="+base)
	}
	if proxy != "" {
		cmd.Env = append(cmd.Env, "HTTP_PROXY="+proxy, "HTTPS_PROXY="+proxy, "ALL_PROXY="+proxy)
	}
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("closure subprocess %s: %v\n%s", mode, err, b)
	}
}

type closureRecord struct {
	Seq   uint64 `json:"seq"`
	MS    uint64 `json:"monotonic_ms"`
	UTC   string `json:"utc"`
	Event string `json:"event"`
	Path  string `json:"path"`
}

func closureTrace(t *testing.T, root string) []closureRecord {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "acceptance-trace.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	body, ok := strings.CutSuffix(string(b), "\n")
	if !ok || body == "" {
		t.Fatalf("empty or unterminated trace %q", b)
	}
	var last uint64
	var result []closureRecord
	for line := range strings.SplitSeq(body, "\n") {
		var e closureRecord
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.Seq != uint64(len(result)+1) || e.MS < last {
			t.Fatalf("invalid record after %d: %s %v", last, line, err)
		}
		if _, err := time.Parse(time.RFC3339Nano, e.UTC); err != nil || !strings.HasSuffix(e.UTC, "Z") {
			t.Fatalf("invalid UTC record: %+v %v", e, err)
		}
		if e.Path != "" {
			rel, err := filepath.Rel(root, e.Path)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				t.Fatalf("trace discloses path outside isolated root: %+v %v", e, err)
			}
		}
		last = e.MS
		result = append(result, e)
	}
	return result
}

func TestPortAcceptanceClosureChild(t *testing.T) {
	mode := os.Getenv(closureMode)
	if mode == "" {
		t.Skip("only the parent launches this test in a synthetic root")
	}
	root := os.Getenv("TOKENSCOPE_ACCEPTANCE_ROOT")
	cfg, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	err = acceptance.BootstrapTrace(cfg)
	if mode == "unterminated" {
		if err == nil || !strings.Contains(err.Error(), "换行") {
			t.Fatalf("unterminated trace must identify missing newline: %v", err)
		}
		return
	}
	if err == nil && mode == "defaults" {
		portNativeAcceptanceDefaultsChild(t, cfg)
		return
	}
	if err != nil || mode != "pricing" {
		t.Fatalf("bootstrap %q: %v", mode, err)
	}
	base := os.Getenv("TOKENSCOPE_ACCEPTANCE_PRICING_BASE")
	for _, endpoint := range []string{modelsdev.Endpoint, openrouter.Endpoint} {
		if u, err := acceptance.PricingURL("", endpoint); err != nil || u != base+endpoint {
			t.Fatalf("refusing network before validating endpoint: %q %v", u, err)
		}
	}
	data := filepath.Join(root, "tokenscope")
	src := filepath.Join(root, "sources", "claude", "projects")
	portWrite(t, filepath.Join(src, "synthetic", "fixture.jsonl"), portClaudeLine("one", 10, "C:/synthetic/project"))
	portWrite(t, filepath.Join(data, "pricing.toml"), portClaudeTariff)
	if got, err := modelsdev.Sync(t.Context(), filepath.Join(data, "pricing-modelsdev.json")); err != nil || got.Count != 1 {
		t.Fatalf("models.dev result %+v %v", got, err)
	}
	if got, err := openrouter.Sync(t.Context(), filepath.Join(data, "pricing-openrouter.json")); err != nil || got.Count != 1 {
		t.Fatalf("OpenRouter result %+v %v", got, err)
	}
	s := report.NewService(report.ServiceConfig{})
	defer s.Close()
	o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}})
	o.AcceptanceRoot = root
	if got, err := s.Summary(t.Context(), o); err != nil || got.Totals.Requests != 1 {
		t.Fatalf("one actual source observation %+v %v", got.Totals, err)
	}
	if err := settings.EnsureTOML(filepath.Join(data, "settings.toml")); err != nil {
		t.Fatal(err)
	}
	for _, e := range closureTrace(t, root) {
		if e.Event == "ccs_open" {
			t.Fatal("implicitly opened CCS before user action")
		}
	}
	ccs, err := ccsimport.DefaultSourcePath()
	if err != nil || ccs != filepath.Join(root, "sources", "cc-switch", "cc-switch.db") {
		t.Fatalf("isolated CCS default: %q %v", ccs, err)
	}
	if err := os.MkdirAll(filepath.Dir(ccs), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sqliteengine.OpenReadWrite(ccs, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "CREATE TABLE synthetic(v INTEGER)"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := evidenceTree(t, filepath.Dir(ccs))
	r, err := ccsimport.OpenReader(t.Context(), ccs, root, 1<<20, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if !sameHashes(before, evidenceTree(t, filepath.Dir(ccs))) {
		t.Fatal("explicit frozen CCS read changed the synthetic source")
	}
}

func portNativeAcceptanceDefaultsChild(t *testing.T, cfg acceptance.Config) {
	t.Helper()
	root := cfg.Root
	d := discovery.ContextForAcceptance(root, discovery.CaptureStartupEnv())
	expected := map[model.AgentKind][]string{
		model.ClaudeCode: {"claude/projects"}, model.Codex: {"codex/sessions", "codex/archived_sessions"},
		model.WorkBuddy: {"workbuddy/projects"}, model.WorkBuddyAI: {"workbuddy-ai/projects"}, model.AntigravityCLI: {"antigravity-cli"},
		model.AntigravityIDE:  {"antigravity-ide"},
		model.CodeBuddyCLI:    {"codebuddy-cli/projects"},
		model.ZCode:           {"zcode/cli/db/db.sqlite"},
		model.DeepSeekHarness: {"deepseek-harness/sessions"},
		model.MiMo:            {"mimocode/mimocode.db"},
		model.Qoder:           {"qoder/projects"},
		model.QoderCN:         {"qoder-cn/projects"},
		model.OpenCode:        {"opencode/opencode.db"},
	}
	for app, relative := range expected {
		want := make([]string, len(relative))
		for i, path := range relative {
			want[i] = filepath.Join(root, "sources", filepath.FromSlash(path))
		}
		if !slices.Equal(d.DefaultRoots[app], want) {
			t.Fatalf("unsafe default sources for %s: %v vs %v", app, d.DefaultRoots[app], want)
		}
	}
	if d.ClaudeMapping != filepath.Join(root, "sources", "claude", "claude.json") || d.Home != "" || !d.Env.AcceptanceIsolated {
		t.Fatalf("not an isolated source/mapping context: %+v", d)
	}
	data := filepath.Join(root, "tokenscope")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	o := portReportOptions(data, nil)
	o.Discovery, o.By, o.AsOf = &d, aggregate.ByDay, time.Date(2026, 8, 4, 0, 0, 0, 0, time.UTC)
	statuses, err := report.SourceStatuses(t.Context(), o)
	if err != nil || len(statuses) != len(expected) {
		t.Fatalf("cannot resolve every supported source %+v %v", statuses, err)
	}
	for _, status := range statuses {
		if status.Agent == model.AntigravityIDE {
			// Disabled by default: no root is probed or published.
			if status.Enabled || status.Exists || status.Files != 0 || status.Dir != "" || status.State != "disabled" {
				t.Fatalf("legacy IDE default status %+v", status)
			}
			continue
		}
		leaf, err := filepath.Rel(filepath.Join(root, "sources"), status.Dir)
		if err != nil || !slices.Contains(expected[status.Agent], filepath.ToSlash(leaf)) || status.Files != 0 || status.Exists {
			t.Fatalf("wrong empty status %+v: rel %s %v", status, leaf, err)
		}
	}
	if err := settings.EnsureTOML(filepath.Join(data, "settings.toml")); err != nil {
		t.Fatal(err)
	}
	if err := report.SaveViewCache(report.ViewCachePath(data), json.RawMessage(`{"synthetic":true}`), cfg.Root); err != nil {
		t.Fatal(err)
	}
	l := logging.InitIn("port-acceptance-defaults", data, logging.Options{})
	if l.Status.State != "ok" || l.Status.Dir == nil || *l.Status.Dir != filepath.Join(data, "logs") {
		t.Fatalf("isolated log sink %+v", l.Status)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	s := portService(t)
	if empty, err := s.Summary(t.Context(), o); err != nil || empty.Totals.Requests != 0 {
		t.Fatalf("missing isolated source roots unexpectedly fell through: %+v %v", empty, err)
	}
	if err := os.MkdirAll(d.DefaultRoots[model.AntigravityCLI][0], 0o700); err != nil {
		t.Fatal(err)
	}
	for i, n := range []int{17, 43} {
		day := i + 1
		folder := d.DefaultRoots[model.Codex][i]
		if i == 0 {
			folder = filepath.Join(folder, "2026", "08", "01")
		}
		log := fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-08-0%dT09:00:00Z","payload":{"id":"s-%d","cwd":"C:/synthetic/fixture"}}
{"type":"turn_context","timestamp":"2026-08-0%dT09:00:01Z","payload":{"model":"gpt-5.6-sol"}}
{"type":"event_msg","timestamp":"2026-08-0%dT09:00:02Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":%d,"output_tokens":10,"total_tokens":%d}}}}
`, day, day, day, day, n, n+10)
		portWrite(t, filepath.Join(folder, fmt.Sprintf("rollout-day-%d.jsonl", day)), log)
	}
	got, err := s.Summary(t.Context(), o)
	if err != nil || got.Totals.Requests != 2 || got.Totals.Tokens.Input.String() != "60" || len(got.Groups) != 3 {
		t.Fatalf("default active and archive collection %+v %v", got, err)
	}
	for i, want := range []string{"17", "43"} {
		g := got.Groups[i]
		if g.Key != fmt.Sprintf("2026-08-0%d", i+1) || g.Requests != 1 || g.Tokens.Input.String() != want || g.Tokens.Output.String() != "10" {
			t.Fatalf("active/archive attribution %+v wanted input %s", g, want)
		}
	}

	zcode := d.DefaultRoots[model.ZCode][0]
	if err := os.MkdirAll(filepath.Dir(zcode), 0700); err != nil {
		t.Fatal(err)
	}
	writer, err := sqliteengine.OpenReadWrite(zcode, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, seedErr := writer.ExecContext(t.Context(), `CREATE TABLE model_usage (
		id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER, status TEXT,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER);
		INSERT INTO model_usage VALUES ('attempt','session','synthetic',1785574800000,'completed',40,3,10,5);`)
	if closeErr := writer.Close(); seedErr != nil || closeErr != nil {
		t.Fatalf("seed isolated ZCode: %v / %v", seedErr, closeErr)
	}
	agent := model.ZCode
	o.Agent = &agent
	got, err = s.Summary(t.Context(), o)
	if err != nil || got.Totals.Requests != 1 || got.Totals.Tokens.Total().String() != "43" {
		t.Fatalf("only the isolated ZCode should contribute: %+v %v", got, err)
	}

	mimo := d.DefaultRoots[model.MiMo][0]
	if err := os.MkdirAll(filepath.Dir(mimo), 0700); err != nil {
		t.Fatal(err)
	}
	writer, err = sqliteengine.OpenReadWrite(mimo, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, seedErr = writer.ExecContext(t.Context(), `CREATE TABLE session(id TEXT PRIMARY KEY, directory TEXT, time_created INTEGER);
		CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);
		CREATE TABLE part(id TEXT PRIMARY KEY, session_id TEXT, message_id TEXT, data TEXT);
		INSERT INTO session VALUES ('s','C:/isolated',1785574790000);
		INSERT INTO message VALUES ('m','s',1785574800000,'{"role":"assistant","modelID":"synthetic","path":{"cwd":"C:/isolated/sub"},"tokens":{"input":8,"output":3,"reasoning":1,"cache":{"read":5,"write":2}}}');
		INSERT INTO part SELECT 'p',session_id,id,json_object('type','step-finish','tokens',json_extract(data,'$.tokens')) FROM message;`)
	if closeErr := writer.Close(); seedErr != nil || closeErr != nil {
		t.Fatalf("seed isolated MiMo: %v / %v", seedErr, closeErr)
	}
	miMoAgent := model.MiMo
	o.Agent = &miMoAgent
	got, err = s.Summary(t.Context(), o)
	if err != nil || got.Totals.Requests != 1 || got.Totals.Tokens.Total().String() != "19" || len(got.MiMoDiagnostics) != 0 {
		t.Fatalf("only the isolated MiMo should contribute: %+v %v", got, err)
	}
}
