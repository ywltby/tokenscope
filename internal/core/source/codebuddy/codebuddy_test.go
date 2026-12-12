package codebuddy_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/codebuddy"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestFiveLineFixture(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "testdata", "fixtures", "codebuddy", "projects"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "demo", "s1.jsonl")
	walk := codebuddy.Discover(root, nil, "")
	if len(walk.Diagnostics) != 0 || !slices.Equal(walk.Files, []string{path}) {
		t.Fatalf("discover %+v", walk)
	}
	f, err := codebuddy.OpenInput(path, root, "")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := codebuddy.Parse(f, path, root)
	if err != nil || got.Stats.LinesSeen != 5 || got.Stats.BadLines != 0 || got.Stats.Events != 2 || len(got.Events) != 2 {
		t.Fatalf("parse %+v %v", got, err)
	}
	for i, want := range []model.TokenCounts{{Input: 200, Output: 40, CacheRead: 1000}, {Input: 100, Output: 7, CacheRead: 400}} {
		e := got.Events[i]
		if e.Agent.String() != "codebuddy-cli" || e.TokenCounts() != want || e.SessionID != "s1" ||
			e.RecordID != fmt.Sprintf(`["step","m1",%d]`, i+1) || e.Line != uint64(3+i) ||
			e.SourcePath != path || e.Project != "C:/work/demo" || e.Model != []string{"hy4-preview", "glm-5.3"}[i] ||
			!e.TS.Equal(time.UnixMilli(1791900000000+int64(i)*1000)) {
			t.Errorf("event %d: %+v", i, e)
		}
	}
	last := got.Events[1]
	if last.EventCWD == nil || last.SessionInitialCWD == nil || *last.EventCWD != "C:/work/demo/sub" || *last.SessionInitialCWD != "C:/work/demo" {
		t.Fatalf("cwd %+v", last)
	}
}

func TestSourceScope(t *testing.T) {
	sandbox := testutil.RecycledTempDir(t)
	root := filepath.Join(sandbox, "projects")
	for _, rel := range []string{
		"p/main.jsonl", "p/main/subagents/member.jsonl", "p/main/tool-results/ignored.jsonl",
		"p/orphan/subagents/s.jsonl", "p/main/subagents/extra/deep.jsonl", "root.jsonl", "p/x.txt", "p/main/subagents/memo.txt",
	} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	main := filepath.Join(root, "p", "main.jsonl")
	sub := filepath.Join(root, "p", "main", "subagents", "member.jsonl")
	for _, scope := range []string{"", sandbox} {
		ledger := discovery.NewDirVisitLedger(true)
		walk := codebuddy.Discover(root, ledger, scope)
		want := []string{main, sub}
		slices.Sort(want)
		if len(walk.Diagnostics) != 0 || !slices.Equal(walk.Files, want) {
			t.Fatalf("scope %q got %+v", scope, walk)
		}
		if got := codebuddy.Discover(root, ledger, scope); len(got.Files) != 0 {
			t.Fatalf("ledger %v", got)
		}
		f, err := codebuddy.OpenInput(sub, root, scope)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		for _, rel := range []string{"root.jsonl", "p/orphan/subagents/s.jsonl", "p/main/tool-results/ignored.jsonl", "p/x.txt"} {
			if f, err := codebuddy.OpenInput(filepath.Join(root, filepath.FromSlash(rel)), root, scope); err == nil {
				f.Close()
				t.Fatalf("opened %s", rel)
			}
		}
		if got := codebuddy.Discover(filepath.Join(sandbox, "missing"), nil, scope); len(got.Files) != 0 || len(got.Diagnostics) != 0 {
			t.Fatalf("missing %+v", got)
		}
	}
}

func TestAnchoredOpenRejectsReplacedAncestorsAndHardLinks(t *testing.T) {
	sandbox := testutil.RecycledTempDir(t)
	scope := filepath.Join(sandbox, "scope")
	parent := filepath.Join(scope, "source")
	projects := filepath.Join(parent, "projects")
	main := filepath.Join(projects, "p", "s.jsonl")
	foreign := filepath.Join(sandbox, "foreign")
	for _, path := range []string{main, filepath.Join(foreign, "projects", "p", "s.jsonl")} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(main, filepath.Join(sandbox, "peer.jsonl")); err != nil {
		t.Fatal(err)
	}
	deny := func(path, boundary string) {
		t.Helper()
		if f, err := codebuddy.OpenInput(path, projects, boundary); err == nil {
			f.Close()
			t.Errorf("opened redirected or hard-linked transcript %s with boundary %q", path, boundary)
		}
	}
	for _, boundary := range []string{"", scope} {
		deny(main, boundary)
	}
	if err := os.Rename(parent, filepath.Join(scope, "old-source")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, parent); err != nil {
		t.Fatal(err)
	}
	for _, boundary := range []string{"", scope} {
		deny(main, boundary)
		if got := codebuddy.Discover(projects, nil, boundary); len(got.Files) != 0 {
			t.Errorf("discovered redirected root: %+v", got)
		}
	}
}

func testRow(provider string) string {
	return `{"type":"message","role":"assistant","sessionId":"child","id":"row","timestamp":1700000000001,"providerData":` + provider + "}"
}

func TestCodeBuddyModelCandidatesNeedAnIdentity(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{"", model.UnknownModel},
		{`"requestModelId":"","model":"",`, model.UnknownModel},
		{`"requestModelId":"-","model":"-._",`, model.UnknownModel},
		{`"requestModelId":"-._","model":" alt.v-2 ",`, "alt.v-2"},
		{`"requestModelId":"a","model":"fallback",`, "a"},
		{`"requestModelId":"vendor/M_1.2:beta","model":"fallback",`, "vendor/M_1.2:beta"},
	} {
		row := testRow("{" + tc.fields + `"usage":{"inputTokens":7,"outputTokens":3}}`)
		got, err := codebuddy.Parse(strings.NewReader(row+"\n"+row), "file", "root")
		if err != nil || !got.PendingTail || got.Stats.BadLines != 0 || len(got.Events) != 1 || got.Events[0].Model != tc.want || got.Events[0].TokenCounts() != (model.TokenCounts{Input: 7, Output: 3}) {
			t.Errorf("fields %q: got %+v / %v, want %q and one complete row", tc.fields, got, err, tc.want)
		}
	}
}

func TestBucketsAndKeys(t *testing.T) {
	const raw = `{"prompt_tokens":1000,"completion_tokens":50,"prompt_cache_hit_tokens":500,"cache_read_input_tokens":600,"cached_tokens":550,` +
		`"prompt_tokens_details":{"cached_tokens":600},"prompt_cache_write_tokens":80,"cache_creation_input_tokens":100,"completion_tokens_details":{"reasoning_tokens":20}}`
	for _, tc := range []struct {
		provider, key, model string
		counts               model.TokenCounts
	}{
		{`{"messageId":"a:b|c","stepSeq":0,"requestModelId":"custom-local:demo","model":"fallback","rawUsage":` + raw + `,"usage":false}`,
			`["step","a:b|c",0]`, "custom-local:demo", model.TokenCounts{Input: 300, Output: 50, CacheRead: 600, CacheWrite: 100}},
		{`{"messageId":"missing-step","requestModelId":"  ","model":"fallback","rawUsage":null,"usage":{"inputTokens":2,"outputTokens":5}}`,
			`["record","row"]`, "fallback", model.TokenCounts{Input: 2, Output: 5}},
		{`{"usage":{"outputTokens":18446744073709551615}}`, `["record","row"]`, "unknown", model.TokenCounts{Output: ^uint64(0)}},
	} {
		got, err := codebuddy.Parse(strings.NewReader(testRow(tc.provider)+"\r\n"), filepath.Join("root", "slug", "parent", "subagents", "member.jsonl"), "root")
		if err != nil || len(got.Events) != 1 {
			t.Fatalf("%+v %v", got, err)
		}
		e := got.Events[0]
		if e.RecordID != tc.key || e.SessionID != "child" || e.Project != "codebuddy-cli:slug" || e.Model != tc.model || e.TokenCounts() != tc.counts {
			t.Errorf("event %+v", e)
		}
	}
}

func TestSessionProjectsAndIdentityEscapes(t *testing.T) {
	rows := []string{
		`{"type":"message","role":"user","sessionId":"one","cwd":"/work/demo"}`,
		`{"type":"message","role":"assistant","sessionId":"two","id":"first","timestamp":-1,"providerData":{"usage":{"outputTokens":1}}}`,
		`{"type":"function_call","sessionId":"one","id":"first","cwd":"/work/demo/sub","timestamp":0,"providerData":{"messageId":"odd:|\"汉","stepSeq":7,"usage":{"outputTokens":1}}}`,
		`{"type":"function_call_result","sessionId":"one","cwd":"/work/moved"}`,
		`{"type":"function_call","sessionId":"one","id":"second","timestamp":1700000000123,"providerData":{"rawUsage":{"completion_tokens":1}}}`,
	}
	got, err := codebuddy.Parse(strings.NewReader(strings.Join(rows, "\n")+"\n"), filepath.Join("projects", "project-slug", "main.jsonl"), "projects")
	if err != nil || len(got.Events) != 3 || got.Stats.BadLines != 0 {
		t.Fatalf("parse %+v %v", got, err)
	}
	first, step, last := got.Events[0], got.Events[1], got.Events[2]
	if first.Project != "codebuddy-cli:project-slug" || first.EventCWD != nil || first.SessionInitialCWD != nil || first.TS.UnixMilli() != -1 {
		t.Errorf("fallback session inherited unrelated cwd: %+v", first)
	}
	if step.RecordID != `["step","odd:|\"汉",7]` || step.Project != "/work/demo" || step.EventCWD == nil || *step.EventCWD != "/work/demo/sub" {
		t.Errorf("step %+v", step)
	}
	if last.RecordID != `["record","second"]` || last.Project != "/work/moved" || last.SessionInitialCWD == nil || *last.SessionInitialCWD != "/work/demo" || last.TS.UnixMilli() != 1700000000123 {
		t.Errorf("last %+v", last)
	}
}

func TestMalformedLinesTailAndIO(t *testing.T) {
	var rows []string
	for _, bad := range []string{
		`"rawUsage":[]`,
		`"rawUsage":{"completion_tokens":-1}`,
		`"rawUsage":{"completion_tokens":null}`,
		`"rawUsage":{"prompt_tokens":1.1}`,
		`"rawUsage":{"prompt_tokens":"4"}`,
		`"usage":{"outputTokens":18446744073709551616}`,
		`"rawUsage":{"prompt_tokens":1,"prompt_cache_write_tokens":2}`,
		`"usage":{"inputTokensDetails":{}}`,
		`"usage":{"inputTokensDetails":[null]}`,
		`"usage":{"inputTokensDetails":[{"cached_tokens":18446744073709551615},{"cached_tokens":1}]}`,
		`"rawUsage":{"prompt_tokens":18446744073709551615,"completion_tokens":1}`,
	} {
		rows = append(rows, testRow("{"+bad+"}"))
	}
	good := testRow("{\"rawUsage\":{\"completion_tokens\":2}}")
	rows = append(rows, "{", strings.Replace(good, "\"child\"", "\"\"", 1), strings.Replace(good, "\"row\"", "\"\"", 1), strings.Replace(good, "1700000000001", "null", 1))
	nBad := len(rows)
	rows = append(rows, testRow("{\"rawUsage\":{}}"), testRow("{}"), good, good)
	input := strings.Join(rows, "\n")
	parse := func(r io.Reader) (int, uint64, uint64, bool) {
		got, err := codebuddy.Parse(r, filepath.Join("root", "p", "session.jsonl"), "root")
		if err != nil {
			t.Fatal(err)
		}
		return len(got.Events), got.Stats.BadLines, got.Stats.SkippedZeroUsage, got.PendingTail
	}
	if n, bad, zero, pending := parse(strings.NewReader(input)); n != 1 || bad != uint64(nBad) || zero != 1 || !pending {
		t.Fatalf("tail: %d bad=%d zero=%d pending=%t", n, bad, zero, pending)
	}
	for _, suffix := range []string{"\n", "\n \t"} {
		if n, bad, zero, pending := parse(strings.NewReader(input + suffix)); n != 2 || bad != uint64(nBad) || zero != 1 || pending {
			t.Fatalf("completed with %q: %d bad=%d zero=%d pending=%t", suffix, n, bad, zero, pending)
		}
	}
	got, err := codebuddy.Parse(io.MultiReader(strings.NewReader(good+"\n"), iotest.ErrReader(io.ErrUnexpectedEOF)), "p", "")
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(got.Events) != 0 || got.Stats.IOErrors != 1 {
		t.Fatalf("io %+v %v", got, err)
	}
}
