package workbuddy_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/workbuddy"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestFrozenWorkBuddyFixtureDiscoveryAndBuckets(t *testing.T) {
	projects := filepath.Join("..", "..", "..", "..", "testdata", "fixtures", "workbuddy", "projects")
	projects, err := filepath.Abs(projects)
	if err != nil {
		t.Fatal(err)
	}
	wantFiles := []string{
		"c-users-u-desktop-demo/sess-main.jsonl",
		"c-users-u-desktop-demo/sess-main/subagents/agent-abc12345.jsonl",
		"empty-project/sess-empty.jsonl",
	}
	wantByRecord := map[string]struct {
		buckets [4]uint64
		session string
		model   string
		line    uint64
	}{
		"wb-msg-1":     {[4]uint64{400, 200, 0, 600}, "wb-sess-main", "deepseek-v4.1-flash", 1},
		"wb-msg-2":     {[4]uint64{500, 300, 0, 1500}, "wb-sess-main", "glm-5.2", 3},
		"wb-msg-3":     {[4]uint64{60, 10, 0, 40}, "wb-sess-main", "kimi-k2.6", 4},
		"wb-msg-4":     {[4]uint64{500, 50, 0, 0}, "wb-sess-main", "hy4-preview", 9},
		"wb-sub-msg-1": {[4]uint64{50, 20, 0, 30}, "wb-sess-subagent-1", "deepseek-v4.1-flash", 0},
	}
	ledger := discovery.NewDirVisitLedger(true)
	for _, agent := range []model.AgentKind{model.WorkBuddy, model.WorkBuddyAI} {
		t.Run(agent.String(), func(t *testing.T) {
			opts := workbuddy.Options{App: agent, ProjectsRoot: projects}
			walk := workbuddy.Discover(opts, ledger, "")
			var paths []string
			for _, p := range walk.Files {
				rel, err := filepath.Rel(projects, p)
				if err != nil {
					t.Fatal(err)
				}
				paths = append(paths, filepath.ToSlash(rel))
			}
			if len(walk.Diagnostics) != 0 || !slices.Equal(paths, wantFiles) {
				t.Fatalf("discovered %q with diagnostics %v, want %q", paths, walk.Diagnostics, wantFiles)
			}
			var stats source.CollectStats
			seen := make(map[string]bool)
			for _, path := range walk.Files {
				parsed, err := workbuddy.ParseFile(path, opts, "")
				if err != nil {
					t.Fatal(err)
				}
				if parsed.Stats.Events != uint64(len(parsed.Events)) {
					t.Fatalf("file stats vs events: %+v", parsed)
				}
				stats.AddFile(parsed)
				stats.FilesScanned++
				for _, event := range parsed.Events {
					want, exists := wantByRecord[event.RecordID]
					buckets := [4]uint64{event.InputTokens, event.OutputTokens, event.CacheWriteTokens, event.CacheReadTokens}
					if !exists || seen[event.RecordID] || buckets != want.buckets || event.SessionID != want.session ||
						event.Model != want.model || event.Line != want.line || event.Agent != agent || event.SourcePath != path ||
						event.Project != "C:/work/wbdemo" || event.CacheWriteSplitKnown || event.CacheWrite5m != 0 || event.CacheWrite1h != 0 {
						t.Errorf("wrong fixture event for %s: %+v, expected %+v", agent, event, want)
					}
					scheme, value, ok := event.NativeIdentity()
					if !ok || scheme != "workbuddy-message" || value != event.SessionID+"|"+event.RecordID {
						t.Errorf("native identity %s,%s,%t for %+v", scheme, value, ok, event)
					}
					if event.RecordID == "wb-msg-1" && event.TS.Format(time.RFC3339Nano) != "2026-08-01T08:00:00Z" {
						t.Errorf("timestamp %s does not match frozen fixture", event.TS)
					}
					if event.RecordID == "wb-msg-2" && (valueOf(event.SessionInitialCWD) != "C:/work/wbdemo" || valueOf(event.EventCWD) != "C:/work/wbdemo/sub") {
						t.Errorf("subdirectory lost its cwd evidence: %+v", event)
					}
					seen[event.RecordID] = true
				}
			}
			if want := (source.CollectStats{FilesScanned: 3, LinesSeen: 11}); stats != want || len(seen) != 5 {
				t.Fatalf("fixture stats = %+v, events %v, want %+v and five unique records", stats, seen, want)
			}
		})
	}
}

func TestWorkBuddyProjectScopeDoesNotDiscoverSiblingsOrSidecars(t *testing.T) {
	fixture := testutil.RecycledTempDir(t)
	projects := filepath.Join(fixture, "projects")
	sub := filepath.Join(projects, "slug")
	trace := filepath.Join(fixture, "traces")
	for _, dir := range []string{sub, trace} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	hit := filepath.Join(sub, "included.JSONL")
	miss := filepath.Join(trace, "excluded.jsonl")
	for _, path := range []string{hit, miss, filepath.Join(fixture, "workbuddy.db"), filepath.Join(sub, "excluded.ndjson"), filepath.Join(sub, "excluded.meta.json")} {
		if err := os.WriteFile(path, []byte(validRow(1234, "msg", normalUsage)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	opts := workbuddy.Options{App: model.WorkBuddy, ProjectsRoot: projects}
	walk := workbuddy.Discover(opts, nil, projects)
	if !slices.Equal(walk.Files, []string{hit}) || len(walk.Diagnostics) != 0 {
		t.Fatalf("project scope files %v, diagnostics %v", walk.Files, walk.Diagnostics)
	}
	got, err := workbuddy.ParseFile(hit, opts, projects)
	if err != nil || len(got.Events) != 1 || got.Events[0].Project != "slug" {
		t.Fatalf("scoped parse = %+v with %v", got, err)
	}
	outside, err := workbuddy.ParseFile(miss, opts, projects)
	if err == nil || outside.Stats != (source.CollectStats{IOErrors: 1}) || len(outside.Events) != 0 {
		t.Fatalf("outside parse = %+v with %v", outside, err)
	}
	opts.ProjectsRoot = filepath.Join(fixture, "missing")
	missing := workbuddy.Discover(opts, nil, "")
	if len(missing.Files) != 0 || len(missing.Diagnostics) != 0 {
		t.Fatalf("caller handles missing-root warning, got %+v", missing)
	}
}

func TestWorkBuddyIncompleteStatusIsNotAnIndependentGate(t *testing.T) {
	input := strings.Join([]string{
		`{"status":"incomplete","providerData":{"error":"synthetic failure"},"timestamp":true}`,
		`{"status":"incomplete","providerData":{"messageId":"no-usage","model":"x","usage":{"prompt_tokens":9999}},"timestamp":1700000000000}`,
		`{"status":"incomplete","providerData":{"model":"x","rawUsage":{"prompt_tokens":9,"completion_tokens":3}},"timestamp":1700000000000}`,
		strings.Replace(validRow(1700000000000, "complete-evidence", normalUsage), `{"sessionId"`, `{"status":"incomplete","sessionId"`, 1),
	}, "\n")
	out := parse(t, input)
	if out.Stats != (source.CollectStats{LinesSeen: 4, Events: 1}) ||
		len(out.Events) != 1 || out.Events[0].RecordID != "complete-evidence" || out.Events[0].Line != 3 {
		t.Fatalf("status/usage rule differs from Rust: %+v", out)
	}
}

func TestWorkBuddyMalformedBucketsAndExactBoundaries(t *testing.T) {
	rows := []string{
		validRow(1700000000000, "negative-cached", `{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":-1},"prompt_cache_hit_tokens":2}`),
		validRow(1700000000000, "cached-too-large", `{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":11}}`),
		validRow(1700000000000, "invalid-write", `{"prompt_tokens":10,"completion_tokens":2,"cache_creation_input_tokens":false}`),
		validRow(1700000000000, "wrong-prompt", `{"prompt_tokens":"10","completion_tokens":2}`),
		validRow(1700000000000, "fraction", `{"prompt_tokens":10,"completion_tokens":2.0}`),
		validRow(1700000000000, "total-overflow", `{"prompt_tokens":18446744073709551615,"completion_tokens":1}`),
		validRow(18446744073709551615, "timestamp-overflow", normalUsage),
		validRow(253402207201000, "above-jiff", normalUsage),
		validRow(253402207200999, "last-jiff", `{"prompt_tokens":18446744073709551615,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":null},"prompt_cache_hit_tokens":1,"cache_creation_input_tokens":null}`),
		validRow(1700000000123, "zero-valued-details-wins", `{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":1,"cache_creation_input_tokens":3,"reasoning_tokens":47,"cache_read_input_tokens":100,"cached_tokens":100}`),
	}
	out := parse(t, strings.Join(rows, "\n"))
	want := source.CollectStats{LinesSeen: 10, BadLines: 8, Events: 2}
	if out.Stats != want || len(out.Events) != 2 {
		t.Fatalf("got %+v, want %+v", out, want)
	}
	last, details := out.Events[0], out.Events[1]
	if last.RecordID != "last-jiff" || last.TS.UnixMilli() != 253402207200999 || last.InputTokens != 18446744073709551614 || last.CacheReadTokens != 1 || last.CacheWriteTokens != 0 {
		t.Errorf("largest legal timestamp and u64 remain exact: %+v", last)
	}
	if details.RecordID != "zero-valued-details-wins" || details.TS.Nanosecond() != 123000000 || details.InputTokens != 10 || details.OutputTokens != 2 || details.CacheReadTokens != 0 || details.CacheWriteTokens != 3 {
		t.Errorf("cache/derived-field precedence differs: %+v", details)
	}
}

func TestWorkBuddyModelRequiresUsableIdentity(t *testing.T) {
	const usage = `{"prompt_tokens":1100,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":100}}`
	row := func(id, primary, fallback string) string {
		return strings.Replace(validRow(1700000000000, id, usage), `"model":"m"`, fmt.Sprintf(`"model":%q,"requestModelId":%q`, primary, fallback), 1)
	}
	log := strings.Join([]string{
		row("backup", "-", " hy3 "),
		row("route", " .-_ ", "custom-local:hy3"),
		row("primary", " hy4 ", "hy3"),
		row("missing", "-", " . -_ "),
	}, "\n")
	for _, app := range []model.AgentKind{model.WorkBuddy, model.WorkBuddyAI} {
		out, err := workbuddy.Parse(strings.NewReader(log), "p/s.jsonl", workbuddy.Options{App: app})
		if err != nil || out.Stats != (source.CollectStats{LinesSeen: 4, Events: 3, SkippedNoModel: 1}) {
			t.Fatalf("%s: %+v, %v", app, out.Stats, err)
		}
		for i, name := range []string{"hy3", "custom-local:hy3", "hy4"} {
			e := out.Events[i]
			if e.Agent != app || e.Model != name || e.TokenCounts() != (model.TokenCounts{Input: 1000, Output: 200, CacheRead: 100}) {
				t.Errorf("%s line %d: %+v", app, i, e)
			}
		}
	}
}

func TestWorkBuddyTypedRowsAndCWDContext(t *testing.T) {
	rows := []string{
		`{"sessionId":"session","cwd":"c:\\work\\alpha","timestamp":true}`,
		`{"sessionId":"session","cwd":"c:\\work\\alpha\\child"}`,
		"",
		strings.Replace(validRow(500, "session-event", normalUsage), `"model":"m"`, `"model":" ","requestModelId":" custom-local:route "`, 1),
		`{"sessionId":"session","cwd":"C:/other/beta","providerData":null}`,
		validRow(600, "new-root", normalUsage),
		`{"sessionId":"other","cwd":45,"timestamp":700,"providerData":{"messageId":"fallback","model":"m","rawUsage":{"prompt_tokens":1,"completion_tokens":0}}}`,
		strings.Replace(validRow(800, "no-model", normalUsage), `"model":"m",`, "", 1),
		strings.Replace(validRow(900, "case-exact", normalUsage), `"rawUsage"`, `"RawUsage"`, 1),
		strings.Replace(validRow(1000, "duplicate", normalUsage), `"sessionId":"session"`, `"sessionId":"session","sessionId":"duplicate"`, 1),
		strings.Replace(validRow(1100, "null-session", normalUsage), `"sessionId":"session"`, `"sessionId":null`, 1),
		strings.Replace(validRow(1200, "raw-not-obj", normalUsage), normalUsage, `"rawUsage-is-not-object"`, 1),
		strings.Replace(validRow(1300, "invalid-surrogate", normalUsage), `"model":"m"`, `"model":"\udc00"`, 1),
		strings.Replace(validRow(1400, "ignored-unknown", normalUsage), `{"sessionId"`, `{"unknown":"\udc00","unknown":1,"sessionId"`, 1),
		`["sequence",null,1500,["seq-msg","m",null,[3,1,{"cached_tokens":1}]]]`,
	}
	out := parse(t, strings.Join(rows, "\n"))
	want := source.CollectStats{LinesSeen: 14, BadLines: 4, SkippedNoModel: 1, Events: 5}
	if out.Stats != want || len(out.Events) != 5 {
		t.Fatalf("got %+v, want %+v", out, want)
	}
	a, b, c, d, e := out.Events[0], out.Events[1], out.Events[2], out.Events[3], out.Events[4]
	if a.Line != 3 || a.Model != "custom-local:route" || a.Project != "C:/work/alpha" ||
		valueOf(a.SessionInitialCWD) != "C:/work/alpha" || valueOf(a.EventCWD) != "C:/work/alpha/child" {
		t.Errorf("subdir tracking or model fallback: %+v", a)
	}
	if b.Project != "C:/other/beta" || valueOf(b.SessionInitialCWD) != "C:/work/alpha" || valueOf(b.EventCWD) != "C:/other/beta" {
		t.Errorf("session switching lost context: %+v", b)
	}
	if c.Project != "slug" || c.EventCWD != nil || c.SessionInitialCWD != nil {
		t.Errorf("no valid cwd must fall back only for this session: %+v", c)
	}
	if d.RecordID != "ignored-unknown" || e.RecordID != "seq-msg" || e.InputTokens != 2 || e.CacheReadTokens != 1 {
		t.Errorf("Rust recognized/ignored structure mismatch: %+v %+v", d, e)
	}
}

func TestWorkBuddyReadErrorDiscardsPartialFileAndInvalidAppRefused(t *testing.T) {
	errRead := errors.New("synthetic read error")
	path := filepath.Join("projects", "session.jsonl")
	opts := workbuddy.Options{App: model.WorkBuddyAI, ProjectsRoot: "projects"}
	reader := io.MultiReader(strings.NewReader(validRow(1, "discard", normalUsage)+"\n"), iotest.ErrReader(errRead))
	got, err := workbuddy.Parse(reader, path, opts)
	if !errors.Is(err, errRead) || len(got.Events) != 0 || got.Stats != (source.CollectStats{IOErrors: 1}) {
		t.Fatalf("non-atomic read failure: %+v, %v", got, err)
	}
	opts.App = model.Codex
	if got, err := workbuddy.Parse(strings.NewReader(validRow(1, "never", normalUsage)), path, opts); err == nil || len(got.Events) != 0 {
		t.Fatalf("WorkBuddy accepted a non-WorkBuddy app: %+v, %v", got, err)
	}
}

func TestPortWorkBuddyRescanAppendAndShanghaiMillisecond(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "projects", "slug-a", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	row := func(ms uint64, id string, input, output int) string {
		return fmt.Sprintf(`{"type":"function_call","sessionId":"s1","cwd":"c:\\work\\a","timestamp":%d,"providerData":{"messageId":%q,"model":"m-a","rawUsage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":0}}}}`+"\n", ms, id, input, output, input+output)
	}
	firstLine := row(1785601800123, "m1", 10, 2)
	if err := os.WriteFile(path, []byte(firstLine), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(want uint64) source.FileParse {
		t.Helper()
		o := workbuddy.Options{App: model.WorkBuddy, ProjectsRoot: filepath.Dir(filepath.Dir(path))}
		walk := workbuddy.Discover(o, nil, root)
		if len(walk.Diagnostics) != 0 || !slices.Equal(walk.Files, []string{path}) {
			t.Fatalf("workbuddy synthetic file set %v diagnostics %v", walk.Files, walk.Diagnostics)
		}
		got, err := workbuddy.ParseFile(path, o, root)
		if err != nil || uint64(len(got.Events)) != want || got.Stats != (source.CollectStats{LinesSeen: want, Events: want}) {
			t.Fatalf("scan %d events: %+v %v", want, got, err)
		}
		return got
	}
	first, again := read(1), read(1)
	if !reflect.DeepEqual(first, again) {
		t.Fatalf("exact parser rescan differs: %#v -> %#v", first, again)
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if ts := first.Events[0].TS; ts.UTC().Format(time.RFC3339Nano) != "2026-08-01T16:30:00.123Z" || ts.In(loc).Format("2006-01-02") != "2026-08-02" {
		t.Fatalf("exact millisecond and civil-day attribution: %v / %v", ts, ts.In(loc))
	}
	if err := os.WriteFile(path, []byte(firstLine+row(1785601900000, "m2", 20, 4)), 0o600); err != nil {
		t.Fatal(err)
	}
	newRows := read(2).Events
	if !reflect.DeepEqual(first.Events[0], newRows[0]) || newRows[0].RecordID != "m1" || newRows[1].RecordID != "m2" || newRows[1].Line != 1 ||
		newRows[1].Project != "C:/work/a" || newRows[1].InputTokens != 20 || newRows[1].OutputTokens != 4 {
		t.Fatalf("appending altered the prior event or failed to attribute new event: %#v", newRows)
	}
}

const normalUsage = `{"prompt_tokens":10,"completion_tokens":2}`

func validRow(ms uint64, id, rawUsage string) string {
	return fmt.Sprintf(`{"sessionId":"session","timestamp":%d,"providerData":{"messageId":%q,"model":"m","rawUsage":%s}}`, ms, id, rawUsage)
}

func valueOf(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func parse(t *testing.T, text string) source.FileParse {
	t.Helper()
	path := filepath.Join("projects", "slug", "file.jsonl")
	out, err := workbuddy.Parse(strings.NewReader(text), path, workbuddy.Options{App: model.WorkBuddy, ProjectsRoot: "projects"})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
