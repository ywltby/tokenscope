package claude_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/claude"
	"github.com/ywltby/tokenscope/internal/testutil"
)

var fixture = filepath.Join("..", "..", "..", "..", "testdata", "fixtures")

func TestClaudeSettingsFollowOnlyTheSameReply(t *testing.T) {
	line := func(id, fields, speed string) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-07-11T15:00:00Z","sessionId":"s",%s"message":{"id":%q,"model":"vendor/raw","usage":{"input_tokens":7,"output_tokens":1%s}}}`, fields, id, speed)
	}
	body := strings.Join([]string{
		line("a", `"effort":"low","perTurnEffort":"max",`, `,"speed":"fast"`),
		line("b", `"isSidechain":true,"perTurnEffort":null,"effort":" high ",`, `,"speed":"standard"`),
		line("a", "", ""),
		line("c", `"perTurnEffort":{},"effort":"bad value",`, `,"speed":"priority"`),
		line("d", `"effort":"low","perTurnEffort":" ",`, `,"speed":42`),
		line("e", "", ""),
	}, "\n")
	out, err := claude.Parse(strings.NewReader(body), "root/p/s.jsonl", "root", nil)
	want := []model.RequestSettings{
		{SpeedTier: "Fast", ReasoningEffort: "max"}, {SpeedTier: "Standard", ReasoningEffort: "high"},
		{SpeedTier: "Fast", ReasoningEffort: "max"}, {}, {ReasoningEffort: "low"}, {},
	}
	if err != nil || out.Stats.BadLines != 0 || len(out.Events) != len(want) {
		t.Fatalf("%+v / %v", out.Stats, err)
	}
	for i, e := range out.Events {
		if e.RequestSettings != want[i] || e.InputTokens != 7 || e.Model != "vendor/raw" {
			t.Errorf("event %d settings %+v, want %+v", i, e.RequestSettings, want[i])
		}
	}
}

func TestFrozenClaudeBasicFixture(t *testing.T) {
	root := filepath.Join(fixture, "claude", "basic")
	paths := []string{filepath.Join(root, "proj-alpha", "sess-a.jsonl"), filepath.Join(root, "proj-beta", "sess-b.jsonl")}
	walk := claude.Discover(root, nil, "")
	if !reflect.DeepEqual(walk.Files, paths) || len(walk.Diagnostics) != 0 {
		t.Fatalf("discovered %+v, want ordered %v", walk, paths)
	}
	var lines, events, bad, synthetic uint64
	var rows []model.UsageEvent
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := claude.Parse(strings.NewReader(string(raw)), path, root, nil)
		if err != nil {
			t.Fatal(err)
		}
		s := parsed.Stats
		lines += s.LinesSeen
		events += s.Events
		bad += s.BadLines
		synthetic += s.SkippedSynthetic
		if s.SkippedSidechain != 0 || s.DuplicatesDropped != 0 || s.IOErrors != 0 {
			t.Errorf("parser excluded observations or recorded I/O errors: %+v", s)
		}
		rows = append(rows, parsed.Events...)
	}
	if lines != 11 || events != 6 || len(rows) != 6 || bad != 3 || synthetic != 1 {
		t.Fatalf("lines/events/array/bad/synthetic = %d/%d/%d/%d/%d", lines, events, len(rows), bad, synthetic)
	}
	if got := rows[0]; got.Agent != model.ClaudeCode || got.Project != "proj-alpha" || got.SourcePath != paths[0] || got.Line != 1 || got.InputTokens != 1000 || got.OutputTokens != 200 || got.CacheReadTokens != 10000 || got.CacheWriteTokens != 5000 {
		t.Errorf("fixture's first row = %+v", got)
	}
	if rows[1].Model != "tencent/hy3:free" || rows[2].RecordID != "msg-x" || rows[4].RecordID != "msg-x" || rows[5].RecordID != "msg-side" || rows[5].InputTokens != 999 {
		t.Errorf("models or observations changed: %+v", rows)
	}
}

func TestFrozenClaudeProjectAttribution(t *testing.T) {
	root := filepath.Join(fixture, "project-path")
	for _, tc := range []struct {
		file                          string
		project, initialCWD, eventCWD []string
	}{
		{"claude-initial-cwd.jsonl", []string{"C:/work/alpha", "C:/work/alpha"}, []string{"C:/work/alpha", "C:/work/alpha"}, []string{"C:/work/alpha", "C:/work/alpha"}},
		{"claude-cwd-drift.jsonl", []string{"C:/work/alpha", "C:/work/alpha"}, []string{"C:/work/alpha", "C:/work/alpha"}, []string{"C:/work/alpha", "C:/work/alpha/sub/deep"}},
		{"claude-multi-session.jsonl", []string{"C:/work/alpha", "D:/other/beta", "C:/work/alpha"}, []string{"C:/work/alpha", "D:/other/beta", "C:/work/alpha"}, []string{"C:/work/alpha", "D:/other/beta", "C:/work/alpha"}},
		{"claude-invalid-cwd.jsonl", []string{"(根目录)", "(根目录)", "(根目录)", "(根目录)"}, []string{"", "", "", ""}, []string{"", "", "", ""}},
		{"session-switch/claude-switch.jsonl", []string{"C:/test", "C:/test", "C:/test", "C:/bee", "C:/bee"}, []string{"C:/test", "C:/test", "C:/test", "C:/test", "C:/test"}, []string{"C:/test", "C:/test/123/456", "C:/test", "C:/bee", "C:/bee/123"}},
		{"session-switch/claude-shell-cd.jsonl", []string{"C:/test", "C:/test"}, []string{"C:/test", "C:/test"}, []string{"C:/test", "C:/test"}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			path := filepath.Join(root, filepath.FromSlash(tc.file))
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := claude.Parse(strings.NewReader(string(raw)), path, filepath.Dir(path), nil)
			if err != nil || parsed.Stats.BadLines != 0 || len(parsed.Events) != len(tc.project) {
				t.Fatalf("parse: events=%d stats=%+v err=%v", len(parsed.Events), parsed.Stats, err)
			}
			for i, event := range parsed.Events {
				if event.Project != tc.project[i] || pointerText(event.SessionInitialCWD) != tc.initialCWD[i] || pointerText(event.EventCWD) != tc.eventCWD[i] {
					t.Errorf("event %d lacks expected project and cwd context: %+v", i, event)
				}
				if tc.file == "claude-multi-session.jsonl" && event.RecordID != []string{"x1", "x2", "x3"}[i] {
					t.Errorf("record reassigned across sessions: %+v", event)
				}
			}
		})
	}
}

func TestClaudeSidechainContextUsesPhysicalLineIndices(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"user","sessionId":"s","cwd":"/root/main"}`,
		"  ",
		assistant("early-side", "m", "{}", `,"isSidechain":true`),
		assistant("side", "m", "{}", `,"isSidechain":true,"cwd":"/other/work"`),
		assistant("main", "m", "{}", `,"cwd":"/root/main/sub"`),
		assistant("side-again", "m", "{}", `,"isSidechain":true,"cwd":12`),
		assistant("synthetic", " <synthetic> ", "{}", ""),
	}, "\r\n")
	parsed, err := claude.Parse(strings.NewReader(raw), filepath.Join("fixture", "branch", "log.jsonl"), "fixture", nil)
	if err != nil || parsed.Stats.LinesSeen != 6 || parsed.Stats.SkippedSynthetic != 1 || parsed.Stats.SkippedSidechain != 0 || parsed.Stats.BadLines != 0 || len(parsed.Events) != 4 {
		t.Fatalf("parse = %+v, %v", parsed, err)
	}
	for i, want := range []struct {
		line                 uint64
		project, init, event string
	}{{2, "/root/main", "/root/main", "/root/main"}, {3, "/other/work", "/other/work", "/other/work"}, {4, "/root/main", "/root/main", "/root/main/sub"}, {5, "/other/work", "/other/work", "/other/work"}} {
		got := parsed.Events[i]
		if got.Line != want.line || got.Project != want.project || pointerText(got.SessionInitialCWD) != want.init || pointerText(got.EventCWD) != want.event {
			t.Errorf("row %d: %+v, want %+v", i, got, want)
		}
	}
}

func TestClaudeCacheWriteSplitIsTrustworthyOrUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, usage       string
		total, five, hour uint64
		known, invalid    bool
	}{
		{"both", `{"cache_creation_input_tokens":9,"cache_creation":{"ephemeral_5m_input_tokens":4,"ephemeral_1h_input_tokens":5}}`, 9, 4, 5, true, false},
		{"known zero", `{"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}}`, 0, 0, 0, true, false},
		{"only one", `{"cache_creation_input_tokens":9,"cache_creation":{"ephemeral_5m_input_tokens":9}}`, 9, 0, 0, false, false},
		{"inconsistent", `{"cache_creation_input_tokens":8,"cache_creation":{"ephemeral_5m_input_tokens":4,"ephemeral_1h_input_tokens":5}}`, 8, 0, 0, false, false},
		{"not integer", `{"cache_creation_input_tokens":9,"cache_creation":{"ephemeral_5m_input_tokens":4.0,"ephemeral_1h_input_tokens":-1}}`, 9, 0, 0, false, false},
		{"null split field", `{"cache_creation":{"ephemeral_5m_input_tokens":null,"ephemeral_1h_input_tokens":0}}`, 0, 0, 0, false, false},
		{"overflow split", `{"cache_creation_input_tokens":9,"cache_creation":{"ephemeral_5m_input_tokens":18446744073709551615,"ephemeral_1h_input_tokens":1}}`, 9, 0, 0, false, false},
		{"invalid total", `{"cache_creation_input_tokens":null}`, 0, 0, 0, false, true},
		{"overflow bucket sum", `{"input_tokens":18446744073709551615,"output_tokens":1}`, 0, 0, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := claude.Parse(strings.NewReader(assistant("msg", "m", tc.usage, "")), "log.jsonl", ".", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.invalid {
				if parsed.Stats.BadLines != 1 || len(parsed.Events) != 0 {
					t.Fatalf("invalid buckets emitted an event: %+v", parsed)
				}
				return
			}
			if parsed.Stats.BadLines != 0 || len(parsed.Events) != 1 {
				t.Fatalf("breakdown must not discard event: %+v", parsed)
			}
			e := parsed.Events[0]
			if e.CacheWriteTokens != tc.total || e.CacheWrite5m != tc.five || e.CacheWrite1h != tc.hour || e.CacheWriteSplitKnown != tc.known || e.ValidateBuckets() != nil {
				t.Errorf("cache split = %+v, want total=%d five=%d hour=%d known=%t", e, tc.total, tc.five, tc.hour, tc.known)
			}
		})
	}
}

func TestClaudeTypedFieldsAndCopyEvidence(t *testing.T) {
	valid := []string{
		assistant("one", " m ", "{}", `,"requestId":"  Req-X ","uuid":"UUID-1 "`),
		assistant("two", "m", "{}", `,"requestId":["x"],"uuid":"uuid"`),
		assistant("three", "m", "{}", `,"requestId":"   ","uuid":"uuid"`),
		assistant("four", "m", "{}", `,"unmodeled":1,"unmodeled":2`),
		`["assistant",false,"2026-08-01T10:14:00Z","s",null,null,null,["five","m",[1,2,3,4]]]`,
		assistant("six", "m", "{}", `,"unmodeled":"\uD800"`),
	}
	invalid := []string{
		assistant("null", "m", "{}", `,"isSidechain":null`),
		assistant("dup", "m", "{}", `,"requestId":"a","requestId":"b"`),
		assistant("dup-bucket", "m", `{"input_tokens":3,"input_tokens":4}`, ""),
		`{"type":"user","cwd":"/valid","message":true}`,
		assistant("bad-bucket", "m", `{"input_tokens":"1"}`, ""),
		strings.Replace(assistant("wrong-model-case", "m", "{}", ""), `"model":`, `"Model":`, 1),
		assistant("bad-surrogate", "m", "{}", `,"requestId":"\uD800"`),
	}
	parsed, err := claude.Parse(strings.NewReader(strings.Join(append(valid, invalid...), "\n")), "log.jsonl", ".", nil)
	if err != nil || parsed.Stats.BadLines != uint64(len(invalid)) || len(parsed.Events) != len(valid) {
		t.Fatalf("strict schema/copy boundary: events=%+v stats=%+v err=%v", parsed.Events, parsed.Stats, err)
	}
	if e := parsed.Events[0]; e.Model != " m " || e.ClaudeCopy == nil || e.ClaudeCopy.RequestID != "  Req-X " || e.ClaudeCopy.UUID != "UUID-1 " {
		t.Errorf("original model or copy evidence changed: %+v", e)
	}
	for _, e := range parsed.Events[1:] {
		if e.ClaudeCopy != nil {
			t.Errorf("guessed copy evidence: %+v", e)
		}
	}
	if got := parsed.Events[4]; got.RecordID != "five" || got.InputTokens != 1 || got.OutputTokens != 2 || got.CacheWriteTokens != 3 || got.CacheReadTokens != 4 {
		t.Errorf("Rust named-struct sequence decoded wrongly: %+v", got)
	}
}

func TestClaudeLossyLogTextButAtomicOnIOFailure(t *testing.T) {
	prefix := assistant("valid", "m", "{}", "") + "\n"
	lossy := strings.Replace(assistant("lossy", "token-replacement", "{}", ""), "token-replacement", "a"+string([]byte{0xe2, 0x80})+"b", 1)
	raw := prefix + string([]byte{0xff}) + "\n" + lossy
	parsed, err := claude.Parse(strings.NewReader(raw), "log.jsonl", ".", nil)
	if err != nil || parsed.Stats.IOErrors != 0 || parsed.Stats.BadLines != 1 || len(parsed.Events) != 2 || parsed.Events[1].Model != "a�b" || parsed.Events[1].Line != 2 {
		t.Fatalf("lossy UTF-8 log read = %+v, %v", parsed, err)
	}
	broken := errors.New("synthetic read failure")
	failed, err := claude.Parse(io.MultiReader(strings.NewReader(prefix), failRead{broken}), "log.jsonl", ".", nil)
	if !errors.Is(err, broken) || failed.Stats.IOErrors != 1 || failed.Stats.Events != 0 || failed.Stats.LinesSeen != 0 || failed.Stats.BadLines != 0 || len(failed.Events) != 0 {
		t.Fatalf("I/O failure partially exposed prefix: %+v, %v", failed, err)
	}
}

func TestClaudeProjectMappingForwardOnlyAndFrozenRevision(t *testing.T) {
	mapping := claude.LoadProjectMapping(filepath.Join(fixture, "project-path", "claude-projects.json"))
	if mapping.State() != claude.MappingLoaded || mapping.Entries() != 2 || mapping.Revision() != "loaded-aaa5a4a6072a421b" || !reflect.DeepEqual(mapping.Conflicts(), []string{"C--work-a-b"}) {
		t.Fatalf("project index state/entries/revision/conflicts = %s %d %q %v", mapping.State(), mapping.Entries(), mapping.Revision(), mapping.Conflicts())
	}
	for slug, want := range map[string]string{"C--work-alpha": "C:/work/alpha", "D--other-alpha-": "D:/other/alpha!"} {
		if got, ok := mapping.Resolve(slug); !ok || got != want {
			t.Errorf("forward mapping %q = %q, %t; want %q", slug, got, ok, want)
		}
	}
	if m := claude.DisabledMapping(); m.State() != claude.MappingDisabled || m.Revision() != "disabled-d76b56741d9489c6" {
		t.Errorf("disabled mapping = %v/%q", m.State(), m.Revision())
	}
	if got := claude.SlugForPath("C:\\work\\中文 🚲"); got != "C--work-----" {
		t.Errorf("slug is not one '-' per non-ASCII scalar: %q", got)
	}
	root := "fixture"
	for _, tc := range []struct {
		dir, project string
		binding      *claude.ProjectMapping
	}{
		{"C--work-alpha", "C:/work/alpha", mapping},
		{"C--work-a-b", "C--work-a-b", mapping},
		{"C--work-alpha-old", "C--work-alpha-old", mapping},
		{"C--work-alpha", "C--work-alpha", nil},
		{filepath.Join("nested", "C--work-alpha"), filepath.Join("nested", "C--work-alpha"), mapping},
		{"", "(根目录)", mapping},
	} {
		got, err := claude.Parse(strings.NewReader(assistant("m1", "m", "{}", "")), filepath.Join(root, tc.dir, "log.jsonl"), root, tc.binding)
		if err != nil || len(got.Events) != 1 || got.Events[0].Project != tc.project {
			t.Errorf("root fallback %q = %+v (%v), want %q", tc.dir, got, err, tc.project)
		}
	}
}

func TestClaudeFallbackRetainsOutsideParentAndRootlessFile(t *testing.T) {
	for _, tc := range []struct{ path, project string }{
		{filepath.Join("elsewhere", "subdirectory", "log.jsonl"), filepath.Join("elsewhere", "subdirectory")},
		{"log.jsonl", "(根目录)"},
	} {
		parsed, err := claude.Parse(strings.NewReader(assistant("m", "m", "{}", "")), tc.path, "configured-root", nil)
		if err != nil || len(parsed.Events) != 1 || parsed.Events[0].Project != tc.project {
			t.Errorf("fallback for path %q = %+v (%v), want %q", tc.path, parsed, err, tc.project)
		}
	}
}

func TestClaudeProjectMappingFingerprintsAndFailures(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "mapping.json")
	if m := claude.LoadCachedProjectMapping(path); m.State() != claude.MappingMissing || m.Revision() != "missing-5718b9f5a6c3e0c1" {
		t.Errorf("missing mapping = %v/%q", m.State(), m.Revision())
	}
	if m := claude.ParseProjectMapping(strings.NewReader("{\"projects\":{\"/broken" + string([]byte{0xff}) + "\":{}}}")); m.State() != claude.MappingUnusable || m.Revision() != "unusable-092c820e969c1b46" {
		t.Errorf("strict mapping UTF-8 failure = %v/%q", m.State(), m.Revision())
	}
	if m := claude.ParseProjectMapping(strings.NewReader(`{"projects":{}}`)); m.State() != claude.MappingLoaded || m.Revision() != "loaded-91147bd8c5074415" {
		t.Errorf("usable empty mapping = %v/%q", m.State(), m.Revision())
	}
	const corrupt = `{"projects":{"/a"!{}}}`
	const usable = `{"projects":{"/a":{}}}`
	const edited = `{"projects":{"/b":{}}}`
	mtime := time.Unix(1700000000, 0)
	write := func(raw string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	write(corrupt, mtime)
	if bad := claude.LoadCachedProjectMapping(path); bad.State() != claude.MappingUnusable {
		t.Errorf("corrupt mapping state = %v", bad.State())
	}
	if len(corrupt) != len(usable) {
		t.Fatal("fixture no longer simulates recovery without a fingerprint change")
	}
	write(usable, mtime)
	before := claude.LoadCachedProjectMapping(path)
	if got, ok := before.Resolve("-a"); !ok || got != "/a" {
		t.Fatalf("unusable mapping stayed cached: %q/%v", got, ok)
	}
	if cached := claude.LoadCachedProjectMapping(path); before != cached {
		t.Fatal("unchanged fingerprint should reuse frozen mapping")
	}
	write(edited, mtime.Add(500*time.Microsecond))
	after := claude.LoadCachedProjectMapping(path)
	if got, ok := after.Resolve("-b"); !ok || got != "/b" || after.Revision() == before.Revision() {
		t.Errorf("same-size sub-ms edit did not invalidate mapping: %q/%v %q→%q", got, ok, before.Revision(), after.Revision())
	}
}

func assistant(id, model, usage, extra string) string {
	return fmt.Sprintf("{\"type\":\"assistant\",\"timestamp\":\"2026-08-01T10:14:00Z\",\"sessionId\":\"s\",\"message\":{\"id\":%q,\"model\":%q,\"usage\":%s}%s}", id, model, usage, extra)
}

func pointerText(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type failRead struct{ err error }

func (r failRead) Read([]byte) (int, error) { return 0, r.err }
