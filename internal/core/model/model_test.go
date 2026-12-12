package model_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestAgentKindPreservesFiveWireIDs(t *testing.T) {
	for _, tc := range []struct {
		agent model.AgentKind
		wire  string
	}{
		{model.ClaudeCode, "claude-code"},
		{model.Codex, "codex"},
		{model.WorkBuddy, "workbuddy"},
		{model.WorkBuddyAI, "workbuddy-ai"},
		{model.AntigravityCLI, "antigravity-cli"},
	} {
		t.Run(tc.wire, func(t *testing.T) {
			if got := tc.agent.String(); got != tc.wire {
				t.Fatalf("String() = %q, want %q", got, tc.wire)
			}
			got, err := model.ParseAgentKind(tc.wire)
			if err != nil || got != tc.agent {
				t.Fatalf("ParseAgentKind(%q) = (%v, %v), want %v", tc.wire, got, err, tc.agent)
			}
			wire, err := json.Marshal(got)
			if err != nil || string(wire) != `"`+tc.wire+`"` {
				t.Fatalf("agent JSON = %s, %v", wire, err)
			}
		})
	}
	for _, bad := range []string{"", "Codex", "codex ", "claude", "not-registered"} {
		if got, err := model.ParseAgentKind(bad); err == nil {
			t.Errorf("ParseAgentKind(%q) accepted as %v", bad, got)
		}
	}
}

func TestCheckedAddU64DoesNotWrapOrSaturate(t *testing.T) {
	for _, tc := range []struct {
		a, b, want uint64
	}{
		{0, 0, 0},
		{1, 42, 43},
		{math.MaxUint64 - 1, 1, math.MaxUint64},
		{math.MaxUint64, 0, math.MaxUint64},
		{0, math.MaxUint64, math.MaxUint64},
	} {
		got, err := model.CheckedAddU64(tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Errorf("CheckedAddU64(%d, %d) = (%d, %v), want (%d, nil)", tc.a, tc.b, got, err, tc.want)
		}
	}
	for _, tc := range [][2]uint64{{math.MaxUint64, 1}, {1, math.MaxUint64}, {math.MaxUint64, math.MaxUint64}} {
		if got, err := model.CheckedAddU64(tc[0], tc[1]); err == nil {
			t.Errorf("CheckedAddU64(%d, %d) accepted overflow as %d", tc[0], tc[1], got)
		}
	}
}

func TestUsageEventValidatesFourBucketsAndSplit(t *testing.T) {
	valid := model.UsageEvent{
		InputTokens: math.MaxUint64 - 8, OutputTokens: 1,
		CacheWriteTokens: 6, CacheReadTokens: 1,
		CacheWrite5m: 4, CacheWrite1h: 2, CacheWriteSplitKnown: true,
	}
	for _, tc := range []struct {
		name string
		row  model.UsageEvent
	}{
		{"exact-max-with-split-not-counted-twice", valid},
		{"all-zero", model.UsageEvent{}},
		{"zero-write-known-split", model.UsageEvent{InputTokens: 7, CacheWriteSplitKnown: true}},
		{"unknown-split-with-write", model.UsageEvent{CacheWriteTokens: 9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.row.ValidateBuckets(); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		mutate func(*model.UsageEvent)
	}{
		{"four-bucket-overflow", func(row *model.UsageEvent) { row.CacheReadTokens++ }},
		{"split-overflow", func(row *model.UsageEvent) { row.CacheWrite5m = math.MaxUint64 }},
		{"split-mismatch", func(row *model.UsageEvent) { row.CacheWrite1h-- }},
		{"unknown-split-cannot-carry-two-amounts", func(row *model.UsageEvent) { row.CacheWriteSplitKnown = false }},
		{"unknown-split-cannot-carry-5m", func(row *model.UsageEvent) {
			row.CacheWriteSplitKnown, row.CacheWrite1h = false, 0
		}},
		{"unknown-split-cannot-carry-1h", func(row *model.UsageEvent) {
			row.CacheWriteSplitKnown, row.CacheWrite5m = false, 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := valid
			tc.mutate(&invalid)
			if err := invalid.ValidateBuckets(); err == nil {
				t.Fatal("invalid event was accepted")
			}
		})
	}
}

func TestNativeIdentityKeepsStrongNamespacesAndWeakCodexSeparate(t *testing.T) {
	for _, tc := range []struct {
		name        string
		row         model.UsageEvent
		scheme      string
		value       string
		shouldExist bool
	}{
		{"claude", model.UsageEvent{Agent: model.ClaudeCode, SessionID: "会话", RecordID: "请求"}, "claude-message", "会话|请求", true},
		{"workbuddy", model.UsageEvent{Agent: model.WorkBuddy, SessionID: "s", RecordID: "r"}, "workbuddy-message", "s|r", true},
		{"workbuddy-ai", model.UsageEvent{Agent: model.WorkBuddyAI, SessionID: "s", RecordID: "r"}, "workbuddy-message", "s|r", true},
		{"antigravity", model.UsageEvent{Agent: model.AntigravityCLI, SessionID: "s", RecordID: "r"}, "antigravity-cli-step", "s|r", true},
		{"codex-recovered", model.UsageEvent{Agent: model.Codex, SessionID: "s", RecordID: "r"}, "codex-response", "codex|1|s|r", true},
		{"codex-parsed", model.UsageEvent{
			Agent: model.Codex, SessionID: "copied", RecordID: "r",
			CodexResponse: &model.CodexResponseIdentity{ThreadID: "original", ResponseID: "r"},
		}, "codex-response", "codex|1|original|r", true},
		{"codex-weak", model.UsageEvent{
			Agent: model.Codex, SessionID: "s", Model: "m", InputTokens: 19,
		}, "", "", false},
		{"codex-evidence-is-not-a-substitute-for-record", model.UsageEvent{
			Agent: model.Codex, SessionID: "s",
			CodexResponse: &model.CodexResponseIdentity{ThreadID: "original", ResponseID: "r"},
		}, "", "", false},
		{"codex-evidence-is-not-a-substitute-for-session", model.UsageEvent{
			Agent: model.Codex, RecordID: "r",
			CodexResponse: &model.CodexResponseIdentity{ThreadID: "original", ResponseID: "r"},
		}, "", "", false},
		{"codex-present-evidence-empty-thread", model.UsageEvent{
			Agent: model.Codex, SessionID: "s", RecordID: "r",
			CodexResponse: &model.CodexResponseIdentity{ResponseID: "r"},
		}, "", "", false},
		{"claude-missing-session", model.UsageEvent{Agent: model.ClaudeCode, RecordID: "r"}, "", "", false},
		{"claude-missing-record", model.UsageEvent{Agent: model.ClaudeCode, SessionID: "s"}, "", "", false},
		{"unknown-kind", model.UsageEvent{Agent: model.AgentKind("bogus"), SessionID: "s", RecordID: "r"}, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme, value, ok := tc.row.NativeIdentity()
			if ok != tc.shouldExist || (ok && (scheme != tc.scheme || value != tc.value)) {
				t.Fatalf("NativeIdentity() = (%q, %q, %v), want (%q, %q, %v)", scheme, value, ok, tc.scheme, tc.value, tc.shouldExist)
			}
			if ok {
				recopied := tc.row
				recopied.SourcePath, recopied.Line = "elsewhere/副本.jsonl", 45
				recopied.InputTokens++
				sc, val, ok := recopied.NativeIdentity()
				if !ok || sc != scheme || val != value {
					t.Fatalf("file or usage changed strong identity to (%q, %q, %v)", sc, val, ok)
				}
			}
		})
	}
}

func TestTokenCountsCheckedAddRejectsEveryOverflowWithoutPartialCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		part func(*model.TokenCounts) *uint64
	}{
		{"input", func(v *model.TokenCounts) *uint64 { return &v.Input }},
		{"output", func(v *model.TokenCounts) *uint64 { return &v.Output }},
		{"cache_write", func(v *model.TokenCounts) *uint64 { return &v.CacheWrite }},
		{"cache_read", func(v *model.TokenCounts) *uint64 { return &v.CacheRead }},
		{"cache_write_5m", func(v *model.TokenCounts) *uint64 { return &v.CacheWrite5m }},
		{"cache_write_1h", func(v *model.TokenCounts) *uint64 { return &v.CacheWrite1h }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := model.TokenCounts{Input: 3}
			second := model.TokenCounts{Input: 4}
			*tc.part(&first) = math.MaxUint64
			*tc.part(&second) = 1
			oldFirst, oldSecond := first, second
			if result, err := first.CheckedAdd(second); err == nil {
				t.Fatalf("overflow accepted as %+v", result)
			}
			if first != oldFirst || second != oldSecond {
				t.Fatalf("failed addition modified an operand: %+v %+v", first, second)
			}
		})
	}
}

func TestTokenCountsKeepKnownSplitOnlyForKnownNonemptyContributions(t *testing.T) {
	known := model.TokenCounts{
		Input: math.MaxUint64, CacheWrite: 10,
		CacheWrite5m: 3, CacheWrite1h: 7, CacheWriteSplitKnown: true,
	}
	unknown := model.TokenCounts{Output: 3}
	empty := model.TokenCounts{}
	for _, tc := range []struct {
		name       string
		left       model.TokenCounts
		right      model.TokenCounts
		wantOutput uint64
		wantKnown  bool
	}{
		{"empty-first", empty, known, 0, true},
		{"empty-last", known, empty, 0, true},
		{"unknown-first", unknown, known, 3, false},
		{"unknown-last", known, unknown, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.left.CheckedAdd(tc.right)
			want := known
			want.Output, want.CacheWriteSplitKnown = tc.wantOutput, tc.wantKnown
			if err != nil || got != want {
				t.Fatalf("CheckedAdd() = (%+v, %v), want (%+v, nil)", got, err, want)
			}
		})
	}
}

func TestBigTokenCountsPromotesPastUint64AndKeepsSplitAmounts(t *testing.T) {
	known := model.TokenCounts{
		Input: math.MaxUint64, Output: 8, CacheWrite: 4, CacheRead: 2,
		CacheWrite5m: 1, CacheWrite1h: 3, CacheWriteSplitKnown: true,
	}
	next := model.TokenCounts{
		Input: 10, Output: 2, CacheWrite: 5, CacheRead: 1,
		CacheWrite5m: 3, CacheWrite1h: 2, CacheWriteSplitKnown: true,
	}
	total := known.ToBig().AddCounts(next)
	assertCountJSON(t, total, map[string]string{
		"input": `"18446744073709551625"`, "output": "10", "cache_write": "9", "cache_read": "3",
		"cache_write_5m": "4", "cache_write_1h": "5", "cache_write_split_known": "true",
	})

	for _, tc := range []struct {
		name string
		base model.BigTokenCounts
		add  model.TokenCounts
	}{
		{"unknown-first", (model.TokenCounts{Output: 1}).ToBig(), known},
		{"unknown-last", known.ToBig(), model.TokenCounts{Output: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.base.AddCounts(tc.add)
			assertCountJSON(t, got, map[string]string{
				"input": `"18446744073709551615"`, "output": "9", "cache_write": "4", "cache_read": "2",
				"cache_write_5m": "1", "cache_write_1h": "3", "cache_write_split_known": "false",
			})
		})
	}
}

func TestTokenCountJSONUsesExactIntegerBoundaryForEveryBucket(t *testing.T) {
	const safe = uint64(1<<53 - 1)
	input := model.TokenCounts{
		Input: safe - 1, Output: safe, CacheWrite: safe + 1, CacheRead: math.MaxUint64,
		CacheWrite5m: safe + 1, CacheWrite1h: 0, CacheWriteSplitKnown: true,
	}
	want := map[string]string{
		"input": "9007199254740990", "output": "9007199254740991",
		"cache_write": `"9007199254740992"`, "cache_read": `"18446744073709551615"`,
		"cache_write_5m": `"9007199254740992"`, "cache_write_1h": "0",
		"cache_write_split_known": "true",
	}
	t.Run("single-event-counters", func(t *testing.T) { assertCountJSON(t, input, want) })
	t.Run("aggregate-counters", func(t *testing.T) { assertCountJSON(t, input.ToBig(), want) })
}

func assertCountJSON(t *testing.T, input any, want map[string]string) {
	t.Helper()
	blob, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(blob, &got); err != nil {
		t.Fatalf("invalid JSON %q: %v", blob, err)
	}
	if len(got) != len(want) {
		t.Fatalf("JSON field count = %d, want %d: %s", len(got), len(want), blob)
	}
	for key, expected := range want {
		if actual := string(got[key]); actual != expected {
			t.Errorf("JSON %q = %q, want %q", key, actual, expected)
		}
	}
}

func TestFourBucketTotalsAndHeapFollowRustContract(t *testing.T) {
	row := model.UsageEvent{
		InputTokens: math.MaxUint64, OutputTokens: 7,
		CacheWriteTokens: 9, CacheReadTokens: 2, CacheWrite5m: 4, CacheWrite1h: 5,
		CacheWriteSplitKnown: true,
	}
	c := row.TokenCounts()
	if got := c.Total().String(); got != "18446744073709551633" {
		t.Fatalf("four-bucket total = %s", got)
	}
	if got := c.PromptTokens(); got != math.MaxUint64 {
		t.Fatalf("daily row threshold calculation wrapped: %d", got)
	}
	if got := (model.TokenCounts{Input: 4, Output: 100, CacheRead: 2}).PromptTokens(); got != 6 {
		t.Fatalf("prompt included output: %d", got)
	}
	a := c.ToBig()
	b := a.Add(a)
	if a.HeapBytes() != 0 || b.HeapBytes() <= 0 || b.Total().String() != "36893488147419103266" {
		t.Fatalf("unexpected aggregate total or memory: %s, %d", b.Total(), b.HeapBytes())
	}
	if b.CacheWrite5m.String() != "8" || b.CacheWrite1h.String() != "10" || !b.CacheWriteSplitKnown {
		t.Fatalf("lost separate cache tiers: %v", b)
	}
}

func TestCodexResponseAliasSeparatesBothIDFields(t *testing.T) {
	seen := make(map[string]bool)
	for _, ids := range [][2]string{{"a", "b|c"}, {"a|b", "c"}, {"α", "β|c"}, {"α|β", "c"}, {"a%7Cb", "c"}, {"a|", "|c"}, {"a", "||c"}} {
		e := model.UsageEvent{Agent: model.Codex, SessionID: ids[0], RecordID: ids[1]}
		scheme, key, ok := e.NativeIdentity()
		if !ok || scheme != "codex-response" || seen[key] {
			t.Fatalf("%v collides at %q", ids, key)
		}
		seen[key] = true
		e.SessionID = "child"
		e.CodexResponse = &model.CodexResponseIdentity{ThreadID: ids[0], ResponseID: ids[1]}
		if _, copy, ok := e.NativeIdentity(); !ok || key != copy {
			t.Fatalf("copied thread changed %q to %q", key, copy)
		}
	}
}

func TestUnknownModelPlaceholderIsAgentScopedAndASCII(t *testing.T) {
	for _, sample := range []struct {
		app  model.AgentKind
		raw  string
		want bool
	}{
		{model.AntigravityCLI, "unknown", true},
		{model.AntigravityCLI, "\t UnKnOwN\u3000", true},
		{model.AntigravityCLI, "un\u212anown", false},
		{model.AntigravityCLI, "provider/unknown", false},
		{model.AntigravityCLI, "unknown:free", false},
		{model.ClaudeCode, "unknown", false},
		{model.WorkBuddyAI, "UNKNOWN", false},
		{model.AgentKind("zcode"), "UNKNOWN", true},
	} {
		if got := sample.app.IsUnknownModel(sample.raw); got != sample.want {
			t.Errorf("%s %q: %t, want %t", sample.app, sample.raw, got, sample.want)
		}
	}
}

func TestZCodeNativeIdentityUsesOnlyLedgerID(t *testing.T) {
	app, err := model.ParseAgentKind("zcode")
	if err != nil {
		t.Fatal(err)
	}
	e := model.UsageEvent{Agent: app, RecordID: "attempt|1", SourcePath: "a|db"}
	scheme, value, ok := e.NativeIdentity()
	if !ok || scheme != "zcode-usage" || value != e.RecordID {
		t.Fatalf("identity = %q, %q, %t", scheme, value, ok)
	}
	key := e.NativeSourceKey()
	e.Line, e.InputTokens, e.SessionID = 999, 42, "s"
	if key != e.NativeSourceKey() {
		t.Fatal("row order or content changed source ownership")
	}
	e.SourcePath, e.RecordID = "a", "db|attempt|1"
	if e.NativeSourceKey() == key {
		t.Fatal("ambiguous source file and request boundary")
	}
}
