package codex_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/codex"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestCodexContentProofUsesOriginalBytes(t *testing.T) {
	// Distinct bytes can have identical parsed lines after newline and
	// replacement-character normalization. Hash the complete original stream.
	for _, body := range []string{"", "{}\n\r\n", "{}\r\n\n", "\xff\n{}", "\ufffd\n{}"} {
		out, err := codex.Parse(strings.NewReader(body), "rollout-synthetic.jsonl")
		want := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		if err != nil || out.ContentSHA256 == nil || *out.ContentSHA256 != want {
			t.Errorf("proof missing or changed for %q: %v / %v", body, out.ContentSHA256, err)
		}
	}
}

func fixture(t *testing.T, name string) io.Reader {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "testdata", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.NewReader(string(b))
}

func linesOf(events []model.UsageEvent) []uint64 {
	var out []uint64
	for _, event := range events {
		out = append(out, event.Line)
	}
	return out
}

func optional(t *testing.T, got *string, want string) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("expected %q, got %v", want, got)
	}
}

func TestBasicRolloutsAndRateLimitFixtures(t *testing.T) {
	a, err := codex.Parse(fixture(t, "codex/basic/2026/07/rollout-a.jsonl"), "fixtures/rollout-a.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if s := a.Stats; s.FilesScanned != 0 || s.LinesSeen != 14 || s.BadLines != 2 ||
		s.SkippedZeroUsage != 1 || s.SkippedNoModel != 1 || s.IgnoredTokenUsageRecord != 0 ||
		s.Events != 5 || s.DuplicatesDropped != 0 {
		t.Fatalf("rollout a stats = %+v", s)
	}
	if got, want := linesOf(a.Events), []uint64{2, 3, 5, 6, 12}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rollout a physical lines = %v, want %v", got, want)
	}
	e := a.Events[0]
	if e.Agent != model.Codex || e.Model != "gpt-5.6-sol" || e.SessionID != "sess-a" || e.Project != "C:/work/alpha" ||
		e.InputTokens != 750 || e.OutputTokens != 100 || e.CacheWriteTokens != 50 || e.CacheReadTokens != 200 ||
		e.CacheWriteSplitKnown || e.CodexResponse != nil {
		t.Fatalf("first count = %+v", e)
	}
	e = a.Events[3]
	if e.RecordID != "resp-1" || e.CodexResponse == nil || *e.CodexResponse != (model.CodexResponseIdentity{ThreadID: "sess-a", ResponseID: "resp-1"}) {
		t.Fatalf("strong response = %+v", e)
	}
	optional(t, e.CodexLegacyOrigin, "native|codex|fixtures/rollout-a.jsonl|7|135a0768aea32492")
	b, err := codex.Parse(fixture(t, "codex/basic/2026/07/rollout-b.jsonl"), "fixtures/rollout-b.jsonl")
	if err != nil || b.Stats.LinesSeen != 3 || b.Stats.Events != 1 || b.Events[0].InputTokens != 80 {
		t.Fatalf("rollout b = %+v, %v", b, err)
	}
	r, err := codex.Parse(fixture(t, "codex/rate-limit-only.jsonl"), "fixtures/rate-limit-only.jsonl")
	if err != nil || r.Stats.LinesSeen != 5 || r.Stats.Events != 2 || r.Stats.BadLines != 0 {
		t.Fatalf("rate limit only = %+v, %v", r, err)
	}
}

func TestPinnedProjectPathFixtures(t *testing.T) {
	for _, tt := range []struct {
		fixture string
		want    []string
	}{
		{"codex-invalid-cwd.jsonl", []string{"C:/work/alpha", "D:/other/beta"}},
		{"codex-cwd-switch.jsonl", []string{"C:/work/alpha", "D:/other/beta", "C:/work/alpha", "C:/work/alpha", model.UnknownProject, "E:/third/gamma"}},
		{"session-switch/codex-switch.jsonl", []string{"C:/test", "C:/test", "C:/bee", "C:/bee", "C:/test"}},
	} {
		t.Run(tt.fixture, func(t *testing.T) {
			out, err := codex.Parse(fixture(t, "project-path/"+tt.fixture), tt.fixture)
			if err != nil || out.Stats.BadLines != 0 {
				t.Fatalf("parse = %+v, %v", out, err)
			}
			var got []string
			for _, e := range out.Events {
				got = append(got, e.Project)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("projects = %v, want %v", got, tt.want)
			}
			if tt.fixture == "codex-invalid-cwd.jsonl" {
				optional(t, out.Events[1].SessionInitialCWD, "D:/other/beta")
				if out.Events[1].SessionID != "new" {
					t.Fatalf("invalid cwd prevented session reset: %+v", out.Events[1])
				}
			}
		})
	}
}

const (
	sourcePath   = "synthetic/rollout.jsonl"
	meta         = "{\"type\":\"session_meta\",\"payload\":{\"id\":\"stale-child\",\"cwd\":\"C:/before\"}}"
	context      = "{\"type\":\"turn_context\",\"payload\":{\"model\":\"m\",\"cwd\":\"C:/before/sub\"}}"
	nextContext  = "{\"type\":\"turn_context\",\"payload\":{\"model\":\"new-model\",\"cwd\":\"D:/after\"}}"
	notification = "{\"type\":\"event_msg\",\"payload\":{\"type\":\"unrelated\"}}"
	usage        = "{\"input_tokens\":100,\"output_tokens\":5,\"cached_input_tokens\":20,\"cache_write_input_tokens\":10,\"total_tokens\":105}"
	usageZero    = "{\"total_tokens\":99999}"
	recordTS     = "2026-07-17T16:02:00Z"
	countTS      = "2026-07-17T16:02:01Z"
)

func record(thread, response, raw string) string {
	return fmt.Sprintf("{\"type\":\"token_usage_record\",\"timestamp\":%q,\"payload\":{\"thread_id\":%q,\"response_id\":%q,\"turn_id\":\"same-turn\",\"usage\":%s}}", recordTS, thread, response, raw)
}

func count(timestamp, raw string) string {
	return fmt.Sprintf("{\"type\":\"event_msg\",\"timestamp\":%q,\"payload\":{\"type\":\"token_count\",\"info\":{\"last_token_usage\":%s}}}", timestamp, raw)
}

func input(rest ...string) io.Reader {
	return strings.NewReader(strings.Join(append([]string{meta, context}, rest...), "\r\n"))
}

func TestRequestSettingsFollowRecordedUsage(t *testing.T) {
	const fast = `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"m","service_tier":"priority","reasoning_effort":"xhigh"}}}`
	const clear = `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"m","reasoning_effort":null}}}`
	const turn = `{"type":"turn_context","payload":{"effort":"persistent"}}`
	const quota = `{"type":"event_msg","timestamp":"2026-07-17T15:02:00Z","payload":{"type":"token_count","info":null,"rate_limits":{}}}`
	c := count(countTS, usage)
	out, err := codex.Parse(input(
		c, fast, c, turn, record("t", "a", usage), quota, clear, c, c,
		`{"type":"turn_context","payload":{"service_tier":"ultrafast","reasoning":{"effort":"high"}}}`,
		record("", "", usage), fast, count(countTS, usageZero),
		context, c, meta, context, c,
		`{"type":"turn_context","payload":{"service_tier":"fast","info":{"effort":"none"}}}`, c,
		`{"type":"turn_context","payload":{"service_tier":"default","effort":" low "}}`, c,
		`{"type":"turn_context","payload":{"service_tier":"other","effort":"unexpected value"}}`, c,
		`{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{}}}`, c,
		fast, `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"effort":"medium"}}}`, c,
		`{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"m","service_tier":null,"reasoning_effort":7}}}`, c,
	), sourcePath)
	want := []model.RequestSettings{
		{}, {SpeedTier: "Fast", ReasoningEffort: "xhigh"}, {SpeedTier: "Fast", ReasoningEffort: "persistent"},
		{SpeedTier: "Standard"}, {SpeedTier: "Ultrafast", ReasoningEffort: "high"},
		{SpeedTier: "Fast"}, {}, {SpeedTier: "Fast", ReasoningEffort: "none"},
		{SpeedTier: "Standard", ReasoningEffort: "low"}, {},
		{}, {SpeedTier: "Fast", ReasoningEffort: "medium"}, {SpeedTier: "Standard"},
	}
	if err != nil || len(out.Events) != len(want) || out.Stats.BadLines != 0 {
		t.Fatalf("parse: %+v %v", out.Stats, err)
	}
	for i, event := range out.Events {
		if event.RequestSettings != want[i] {
			t.Errorf("request %d: got %+v, want %+v", i, event.RequestSettings, want[i])
		}
	}
}

func TestQuotaNoticeDoesNotConsumeUsagePair(t *testing.T) {
	const quota = `{"type":"event_msg","timestamp":"2026-07-17T15:02:00Z","payload":{"type":"token_count","info":null,"rate_limits":{"primary":{"used_percent":12}}}}`
	const noLast = `{"type":"event_msg","timestamp":"2026-07-17T15:02:00Z","payload":{"type":"token_count","info":{},"rate_limits":{}}}`
	strong, weak := record("stale-child", "r1", usage), record("", "", usage)
	full, zero := count(countTS, usage), count(countTS, usageZero)
	for _, tt := range []struct {
		name  string
		lines []string
		want  []uint64
		bad   uint64
	}{
		{"strong", []string{strong, quota, full}, []uint64{2}, 0},
		{"weak", []string{weak, quota, zero}, []uint64{2}, 0},
		{"multiple", []string{strong, quota, strings.Replace(quota, `"info":null,`, "", 1), full}, []uint64{2}, 0},
		{"bad-time", []string{weak, strings.Replace(quota, "2026-07-17T15:02:00Z", "bad", 1), zero}, []uint64{2}, 1},
		{"ill-typed-time", []string{weak, strings.Replace(quota, `"2026-07-17T15:02:00Z"`, "7", 1), zero}, []uint64{2}, 1},
		{"no-last", []string{strong, quota, noLast, full}, []uint64{2, 5}, 1},
		{"invalid-last", []string{weak, quota, count(countTS, `{"input_tokens":null}`), zero}, nil, 1},
		{"other-count", []string{strong, quota, count(countTS, `{"input_tokens":2,"total_tokens":2}`), full}, []uint64{2, 4, 5}, 0},
		{"two-responses", []string{strong, quota, full, record("stale-child", "r2", usage), full}, []uint64{2, 5}, 0},
		{"new-turn", []string{strong, quota, context, full}, []uint64{2, 5}, 0},
		{"new-session", []string{strong, quota, meta, context, full}, []uint64{2, 6}, 0},
		{"weak-eof", []string{weak, quota}, nil, 0},
		{"second-count", []string{strong, quota, full, full}, []uint64{2, 5}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := codex.Parse(input(tt.lines...), sourcePath)
			if err != nil || !reflect.DeepEqual(linesOf(got.Events), tt.want) || got.Stats.BadLines != tt.bad {
				t.Fatalf("lines %v, want %v, stats %+v / %v", linesOf(got.Events), tt.want, got.Stats, err)
			}
			if len(got.Events) > 0 && (got.Events[0].CodexLegacyOrigin != nil || got.Events[0].TokenCounts() != (model.TokenCounts{Input: 70, Output: 5, CacheWrite: 10, CacheRead: 20})) {
				t.Fatalf("incorrect v6 mirror or buckets: %+v", got.Events[0])
			}
		})
	}
}

func TestStrongObservationNativeThreadLegacyMirrorAndPhysicalLines(t *testing.T) {
	out, err := codex.Parse(input(
		record("parent-thread", "r1", usage), notification, count(countTS, usage),
		record("parent-thread", "r2", usage), "", count(countTS, usage),
		record("child-thread", "r1", usage), count(countTS, usageZero),
	), sourcePath)
	if err != nil || out.Stats.LinesSeen != 9 || out.Stats.Events != 3 ||
		out.Stats.BadLines != 0 || out.Stats.SkippedZeroUsage != 1 || out.Stats.IgnoredTokenUsageRecord != 0 {
		t.Fatalf("strong observations = %+v, %v", out, err)
	}
	if got := linesOf(out.Events); !reflect.DeepEqual(got, []uint64{2, 5, 8}) {
		t.Fatalf("physical strong lines = %v", got)
	}
	for i, want := range []model.CodexResponseIdentity{{ThreadID: "parent-thread", ResponseID: "r1"}, {ThreadID: "parent-thread", ResponseID: "r2"}, {ThreadID: "child-thread", ResponseID: "r1"}} {
		e := out.Events[i]
		if e.CodexResponse == nil || *e.CodexResponse != want || e.SessionID != want.ThreadID || e.RecordID != want.ResponseID || e.TS.UTC().Format("2006-01-02T15:04:05Z") != recordTS {
			t.Fatalf("event %d = %+v, want original identity %+v", i, e, want)
		}
	}
	optional(t, out.Events[0].CodexLegacyOrigin, "native|codex|synthetic/rollout.jsonl|4|6171b7e5f9a3f9a7")
	if out.Events[1].CodexLegacyOrigin != nil {
		t.Fatal("blank physical line must terminate legacy mirror only")
	}
	optional(t, out.Events[2].CodexLegacyOrigin, "native|codex|synthetic/rollout.jsonl|8|a0c1d0b55b32b02c")
}

func TestStrongCountGuardAndLegacyMirrorAreDifferentWindows(t *testing.T) {
	out, err := codex.Parse(input(
		record("parent-thread", "r1", usage), context, count(countTS, usage),
		record("parent-thread", "r2", usage),
		count(countTS, "{\"input_tokens\":2,\"output_tokens\":1,\"total_tokens\":3}"),
		count(countTS, usage),
		record("parent-thread", "r3", usage),
		count("not-a-time", "{\"input_tokens\":100,\"output_tokens\":5,\"cached_input_tokens\":20,\"cache_write_input_tokens\":10,\"total_tokens\":7}"),
	), sourcePath)
	if err != nil || out.Stats.Events != 6 || out.Stats.BadLines != 0 {
		t.Fatalf("strong guard = %+v, %v", out, err)
	}
	if got := linesOf(out.Events); !reflect.DeepEqual(got, []uint64{2, 4, 5, 6, 7, 8}) {
		t.Fatalf("physical strong/count lines = %v", got)
	}
	optional(t, out.Events[0].CodexLegacyOrigin, "native|codex|synthetic/rollout.jsonl|4|6171b7e5f9a3f9a7")
	if out.Events[1].CodexResponse != nil || out.Events[2].CodexLegacyOrigin != nil || out.Events[5].CodexLegacyOrigin != nil {
		t.Fatalf("new turn and mismatching (or malformed-ts) legacy mirror: %+v", out.Events)
	}
}

func TestWeakCompactionUsesRecordContextAndConsumesSlot(t *testing.T) {
	out, err := codex.Parse(input(
		record("", "response-without-thread", usage), nextContext,
		count("not-a-time", usageZero), count(countTS, usageZero),
		record("", "", usage), count(countTS, usage),
		record("", "", usage), "{\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"last_token_usage\":{\"input_tokens\":null}}}}",
		count(countTS, usageZero), record("", "", usage),
	), sourcePath)
	if err != nil || out.Stats.IgnoredTokenUsageRecord != 3 || out.Stats.SkippedZeroUsage != 2 ||
		out.Stats.BadLines != 1 || out.Stats.Events != 2 {
		t.Fatalf("weak compaction = %+v, %v", out, err)
	}
	if got := linesOf(out.Events); !reflect.DeepEqual(got, []uint64{2, 7}) {
		t.Fatalf("weak compaction lines = %v", got)
	}
	e := out.Events[0]
	if e.Model != "m" || e.Project != "C:/before" || e.SessionID != "stale-child" ||
		e.InputTokens != 70 || e.OutputTokens != 5 || e.CacheReadTokens != 20 || e.CacheWriteTokens != 10 ||
		e.RecordID != "" || e.CodexResponse != nil || e.CodexLegacyOrigin != nil || e.TS.UTC().Format("2006-01-02T15:04:05Z") != recordTS {
		t.Fatalf("original compacted fact = %+v", e)
	}
	optional(t, e.EventCWD, "C:/before/sub")
	optional(t, e.SessionInitialCWD, "C:/before")
	if out.Events[1].Project != "D:/after" || out.Events[1].Model != "new-model" {
		t.Fatalf("matched weak record should use count context: %+v", out.Events[1])
	}
}

func TestMalformedStrictFieldsAndTolerantContext(t *testing.T) {
	out, err := codex.Parse(input(
		count(countTS, "{\"input_tokens\":1e2,\"total_tokens\":100}"),
		count(countTS, "{\"input_tokens\":18446744073709551615,\"output_tokens\":1,\"total_tokens\":0}"),
		count(countTS, "{\"input_tokens\":2,\"cached_input_tokens\":3,\"total_tokens\":2}"),
		count(countTS, "{\"input_tokens\":1,\"input_tokens\":2,\"total_tokens\":2}"),
		"{\"type\":\"turn_context\",\"payload\":{\"cwd\":7,\"model\":[]}}",
		"{\"type\":\"event_msg\",\"payload\":{\"type\":\"thread_settings_applied\",\"thread_settings\":{\"model\":\"settings-m\"}}}",
		count(countTS, usage),
		"{\"type\":\"session_meta\",\"payload\":null}",
		"{\"type\":\"turn_context\",\"payload\":{\"model\":\"after-reset\"}}",
		record("authoritative-id", "same-response", usage),
	), sourcePath)
	if err != nil || out.Stats.BadLines != 5 || out.Stats.Events != 1 || out.Stats.IgnoredTokenUsageRecord != 1 {
		t.Fatalf("strict and tolerant fields = %+v, %v", out, err)
	}
	e := out.Events[0]
	if e.Model != "settings-m" || e.Project != "C:/before" || e.Line != 8 {
		t.Fatalf("context loss after invalid field: %+v", e)
	}
	optional(t, e.EventCWD, "C:/before/sub")
}

func TestMalformedRawValuesOnlyInKnownFieldsAffectTypedBoundaries(t *testing.T) {
	// Rust's generic JSON parser requires paired escapes and representable
	// numbers. In the live typed envelope, serde ignores unknown values
	// without interpreting them but still checks every encountered key.
	for _, tt := range []struct {
		name, field string
		bad, events uint64
		mirror      bool
	}{
		{"known invalid high surrogate", "\"model\":\"\\ud800\"", 1, 1, false},
		{"known invalid low surrogate nested", "\"model\":{\"x\":\"\\udfff\"}", 1, 1, false},
		{"unknown invalid surrogate value", "\"unseen\":\"\\udfff\"", 0, 2, false},
		{"invalid key", "\"\\ud800\":\"m\"", 1, 1, false},
		{"known overflow", "\"model\":1e400", 1, 1, false},
		{"unknown overflow", "\"unseen\":1e400", 0, 2, false},
		{"valid surrogate pair", "\"model\":\"\\ud800\\udfff\"", 0, 2, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			boundary := "{\"type\":\"turn_context\",\"payload\":{" + tt.field + "}}"
			got, err := codex.Parse(input(record("parent-thread", "r1", usage), boundary, count(countTS, usage)), sourcePath)
			if err != nil || got.Stats.BadLines != tt.bad || got.Stats.Events != tt.events || (got.Events[0].CodexLegacyOrigin != nil) != tt.mirror {
				t.Fatalf("wire boundary = %+v, %v", got, err)
			}
		})
	}
}

type failedReader struct{}

var readError = errors.New("synthetic read failure")

func (failedReader) Read([]byte) (int, error) { return 0, readError }

func TestReaderFailureDiscardsPartialParseAndLargeLineIsStreamed(t *testing.T) {
	valid := strings.Join([]string{
		meta, context, "{\"ignored\":\"" + strings.Repeat("x", 150000) + "\"}", count(countTS, usage),
	}, "\n")
	out, err := codex.Parse(strings.NewReader(valid), sourcePath)
	if err != nil || out.Stats.LinesSeen != 4 || out.Stats.BadLines != 0 || out.Stats.Events != 1 {
		t.Fatalf("long line and final newline-free count = %+v, %v", out, err)
	}
	out, err = codex.Parse(io.MultiReader(strings.NewReader(valid+"\n"), failedReader{}), sourcePath)
	if !errors.Is(err, readError) || out.Stats.IOErrors != 1 || out.Stats.LinesSeen != 0 ||
		out.Stats.Events != 0 || len(out.Events) != 0 || out.ContentSHA256 != nil || len(out.Retractions) != 0 {
		t.Fatalf("failed streaming read committed a partial parse: %+v, %v", out, err)
	}
}

func TestHistoryFileDiscoveryFilter(t *testing.T) {
	for path, want := range map[string]bool{
		"synthetic/history.jsonl": false, "synthetic/HisTorY.JSONL": false,
		"synthetic/history.jsonl/rollout.jsonl": true, "synthetic/custom.jsonl": true,
	} {
		if got := codex.IsRolloutCandidate(path); got != want {
			t.Errorf("IsRolloutCandidate(%q) = %t, want %t", path, got, want)
		}
	}
}

func TestDiscoverSessionAndArchiveRoots(t *testing.T) {
	fixtureRoot := testutil.RecycledTempDir(t)
	isolated := filepath.Join(fixtureRoot, "isolated")
	sessions := filepath.Join(isolated, "sessions")
	archive := filepath.Join(isolated, "archived_sessions")
	outside := filepath.Join(fixtureRoot, "outside")
	makeFixture := func(base string, parts ...string) string {
		name := filepath.Join(append([]string{base}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	a := makeFixture(archive, "older.JSONL")
	b := makeFixture(sessions, "2026", "07", "custom.jsonl")
	makeFixture(sessions, "HiStOrY.JSONL")
	makeFixture(archive, "nested", "history.jsonl")
	makeFixture(archive, "nested", "ignored.txt")
	makeFixture(outside, "outside.jsonl")
	missing := filepath.Join(isolated, "missing-root")
	want := []string{a, b}
	got := codex.Discover([]string{sessions, missing, archive, sessions}, nil, "")
	if !reflect.DeepEqual(got.Files, want) || len(got.Diagnostics) != 0 {
		t.Fatalf("ordinary discovery = %+v, want files %v and no duplicate missing-root diagnostic", got, want)
	}
	ledger := discovery.NewDirVisitLedger(true)
	got = codex.Discover([]string{sessions, outside, archive, sessions}, ledger, isolated)
	if !reflect.DeepEqual(got.Files, want) || len(got.Diagnostics) != 1 || !strings.Contains(got.Diagnostics[0], strconv.Quote(outside)) {
		t.Fatalf("isolated discovery = %+v, want files %v and an outside-root diagnostic", got, want)
	}
	if repeat := codex.Discover([]string{sessions, archive}, ledger, isolated); len(repeat.Files) != 0 || len(repeat.Diagnostics) != 0 {
		t.Fatalf("visited roots unexpectedly rediscovered: %+v", repeat)
	}
}
