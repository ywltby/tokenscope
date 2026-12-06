package antigravity

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
)

const transcriptTestUTC = "2026-08-01T01:02:03.123Z"

func TestTranscriptFinalizedStepsAndPhysicalRawFingerprint(t *testing.T) {
	const path = "synthetic/transcript.jsonl"
	project := "C:/synthetic/project"
	max := uint64(18446744073709551615)
	raw := transcriptTestBytes(t,
		doneStep(9, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 4, "output_tokens": 0, "cache_read_tokens": 2, "cache_write_tokens": 3}),
		"\r",
		doneStep(1, "PLANNER_RESPONSE", "MODEL", " Vendor/Exact:v2 ", map[string]any{"input_tokens": 6}),
		doneStep(5, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 0}),
		doneStep(4, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 7}),
		doneStep(4, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 0}),
		doneStep(9, "PLANNER_RESPONSE", "MODEL", "wrong-overflow-model", map[string]any{"input_tokens": max, "cache_write_tokens": 1}),
		doneStep(6, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"output_tokens": nil}),
		doneStep(1, "PLANNER_RESPONSE", "MODEL", "wrong-pending-model", map[string]any{"status": "RUNNING", "input_tokens": 0}),
		doneStep(1, "PLANNER_RESPONSE", "MODEL", "wrong-no-evidence-model", nil),
		doneStep(2, "CHECKPOINT", "SYSTEM", "", map[string]any{"output_tokens": 0}),
		doneStep(7, "CHECKPOINT", "SYSTEM", "", map[string]any{"cache_read_tokens": 8, "created_at": "2026-08-01T01:02:03+00:00"}),
		doneStep(11, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 4, "created_at": "2026-08-01T01:02:03+01:00"}),
		doneStep(12, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 4, "created_at": "2026-08-01T01:02:03z"}),
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":13,"created_at":"2026-08-01T01:02:03Z","input_tokens":2,"model":"`+"\xff"+`"}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":14,"created_at":"2026-08-01T01:02:03Z","input_tokens":7,"body":"`+"\xff"+`UNUSED-SECRET"}`,
		`{"type":`,
		"\f",
		"\v",
		doneStep(10, "CHECKPOINT", "SYSTEM", "wrong-empty-checkpoint-model", nil),
	)
	raw = append([]byte{0xef, 0xbb, 0xbf}, raw...)
	out, candidates := parseTranscript(raw, "ConV", &project, path, false)
	wantStats := source.CollectStats{LinesSeen: 20, BadLines: 7, SkippedZeroUsage: 3, Events: 4}
	wantRetract := []string{"ConV|2", "ConV|4", "ConV|5"}
	digest := sha256.Sum256(raw)
	if out.Stats != wantStats || len(candidates) != 0 || !slices.Equal(out.Retractions, wantRetract) ||
		out.ContentSHA256 == nil || *out.ContentSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("terminal transcript output = %+v, steps %v; want %+v, retract %v, raw SHA-256 %x", out, candidates, wantStats, wantRetract, digest)
	}
	wantEvents := []struct {
		id      string
		line    uint64
		buckets [4]uint64
	}{
		{"1", 2, [4]uint64{6, 0, 0, 0}},
		{"7", 11, [4]uint64{0, 0, 0, 8}},
		{"9", 0, [4]uint64{4, 0, 3, 2}},
		{"14", 15, [4]uint64{7, 0, 0, 0}},
	}
	if len(out.Events) != len(wantEvents) {
		t.Fatalf("events = %+v; want %d", out.Events, len(wantEvents))
	}
	for i, got := range out.Events {
		want := wantEvents[i]
		buckets := [4]uint64{got.InputTokens, got.OutputTokens, got.CacheWriteTokens, got.CacheReadTokens}
		scheme, identity, ok := got.NativeIdentity()
		if got.RecordID != want.id || got.Line != want.line || got.Agent != model.AntigravityCLI || got.Model != "Vendor/Exact:v2" ||
			got.SessionID != "ConV" || got.SourcePath != path || got.Project != project || got.EventCWD == nil || *got.EventCWD != project ||
			got.SessionInitialCWD == nil || *got.SessionInitialCWD != project || got.CacheWriteSplitKnown || buckets != want.buckets ||
			!ok || scheme != "antigravity-cli-step" || identity != "ConV|"+want.id {
			t.Errorf("event %d = %+v, want %+v, project %s and native identity", i, got, want, project)
		}
	}
	serialized, err := json.Marshal(out)
	if err != nil || bytes.Contains(serialized, []byte("UNUSED-SECRET")) {
		t.Fatalf("ignored content leaked: marshal error %v", err)
	}
}

func TestTranscriptSettingsBodyBoundaryModesAndNativeCandidates(t *testing.T) {
	request := "<USER_REQUEST>USER-SECRET</USER_REQUEST>"
	set := func(name string) string {
		return "<USER_SETTINGS_CHANGE>The user changed setting " + "`Model Selection`" + " from Current to " + name + ".</USER_SETTINGS_CHANGE>"
	}
	rows := []any{
		doneStep(17, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 1}),
		doneStep(0, "PLANNER_RESPONSE", "MODEL", "---", map[string]any{"input_tokens": 1}),
		selectStep(1, request+set("Claude Opus 4.6 (Thinking)")),
		doneStep(2, "PLANNER_RESPONSE", "MODEL", "GeMiNi-FlAsH-WoRkEr-AgY", map[string]any{"input_tokens": 1}),
		doneStep(3, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 1}),
		selectStep(4, request+set("Orchestrator (Neon)")),
		doneStep(5, "PLANNER_RESPONSE", "MODEL", "(Unknown)", map[string]any{"input_tokens": 1}),
		doneStep(6, "PLANNER_RESPONSE", "MODEL", "provider/_._", map[string]any{"input_tokens": 1}),
		doneStep(7, "CHECKPOINT", "SYSTEM", "Gemini Flash", map[string]any{"input_tokens": 1}),
		doneStep(8, "PLANNER_RESPONSE", "MODEL", "Vendor/Exact Model:High", map[string]any{"input_tokens": 1}),
		doneStep(9, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 1}),
		selectStep(10, "<USER_REQUEST>"+set("Fake")+"</USER_REQUEST>"),
		doneStep(11, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 1}),
		selectStep(12, request+set("Overwritten Model")),
		`{"type":"USER_INPUT","source":"USER_EXPLICIT","step_index":12,"content":"` + "\xff" + `"}`,
		doneStep(13, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 1}),
		selectStep(14, request+set("Fake Before Last Close")+request+"<USER_SETTINGS_CHANGE>"+set("Nested Fake")+"</USER_SETTINGS_CHANGE>"+set("`Final Model`")),
		doneStep(14, "PLANNER_RESPONSE", "MODEL", "", map[string]any{"input_tokens": 1}),
		doneStep(16, "PLANNER_RESPONSE", "MODEL", "Vendor/Zero-Model", map[string]any{"input_tokens": 0}),
	}
	raw := transcriptTestBytes(t, rows...)
	out, noCandidates := parseTranscript(raw, "conv", nil, "pseudo", false)
	want := []string{"0=unknown", "2=unknown", "3=claude-opus-4.6-thinking", "5=unknown", "6=unknown", "7=unknown",
		"8=Vendor/Exact Model:High", "9=Vendor/Exact Model:High", "11=Vendor/Exact Model:High",
		"13=Vendor/Exact Model:High", "14=final-model", "17=Vendor/Zero-Model"}
	var got []string
	for _, ev := range out.Events {
		got = append(got, ev.RecordID+"="+ev.Model)
		if ev.Project != "(未知)" || ev.EventCWD != nil || ev.SessionInitialCWD != nil {
			t.Errorf("unknown workspace inferred from another fact: %+v", ev)
		}
	}
	if !slices.Equal(got, want) || len(noCandidates) != 0 || out.Stats != (source.CollectStats{LinesSeen: 19, SkippedZeroUsage: 1, Events: 12}) ||
		!slices.Equal(out.Retractions, []string{"conv|16"}) {
		t.Fatalf("model history/counters = %q, %+v; want %q", got, out, want)
	}
	candidateParse, indexes := parseTranscript(raw, "conv", nil, "", true)
	if !slices.Equal(indexes, []uint64{0, 2, 5, 6}) || candidateParse.ContentSHA256 != nil ||
		len(candidateParse.Events) != 0 || len(candidateParse.Retractions) != 0 || candidateParse.Stats != (source.CollectStats{LinesSeen: 19}) {
		t.Fatalf("candidate scan = %v %+v", indexes, candidateParse)
	}
	wire, err := json.Marshal(out)
	if err != nil || strings.Contains(string(wire), "USER-SECRET") {
		t.Fatalf("settings body retained in parse output: %v", err)
	}
}

func TestClassifyTranscriptAndNativeModelExactEvidence(t *testing.T) {
	tests := []struct {
		input string
		kind  modelEvidenceKind
		slug  string
	}{
		{"", modelAbsent, ""}, {"None", modelAbsent, ""}, {"(UnKnOwN)", modelAbsent, ""},
		{"provider/_._:tier", modelAbsent, ""}, {"vendor/:tier", modelAbsent, ""}, {"foo\x00bar", modelAbsent, ""},
		{"<tool-use>model", modelAbsent, ""}, {"Orchestrator Carbon", modelMode, ""}, {"Gemini Pro Orchestrator G1 Pro", modelMode, ""},
		{"GeMiNi-FlAsH-WoRkEr-AgY", modelMode, ""}, {"Gemini Flash", modelMode, ""},
		{"Gemini Flash 3", modelConcrete, "gemini-flash-3"}, {" Vendor/Exact:v2 ", modelConcrete, "Vendor/Exact:v2"},
		{"Claude Opus 4.6 (Thinking)", modelConcrete, "claude-opus-4.6-thinking"},
		{"前缀 (High) 模型", modelConcrete, "前缀-high-模型"},
	}
	for _, tt := range tests {
		if got, slug := classifyModel(tt.input); got != tt.kind || slug != tt.slug {
			t.Errorf("classifyModel(%q) = %d %q, want %d %q", tt.input, got, slug, tt.kind, tt.slug)
		}
	}
}

func TestTranscriptSerdeUsesOnlyRelevantFieldsAndExactNames(t *testing.T) {
	raw := transcriptTestBytes(t,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":0,"created_at":"2026-08-01T01:02:03Z","Input_tokens":2}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":1,"created_at":"2026-08-01T01:02:03Z","input_tokens":1,"input_tokens":2}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":2,"created_at":"2026-08-01T01:02:03Z","input_tokens":2,"unused":"\udc00","unused":{"too-large":1e9999}}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":3,"created_at":"2026-08-01T01:02:03Z","input_tokens":3,"model":"\udc00"}`,
		`["PLANNER_RESPONSE","MODEL","DONE",4,"2026-08-01T01:02:03Z",null,4]`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":5,"created_at":"2026-08-01T01:02:03Z","input_tokens":5,"model":{"n":1e9999}}`,
		`{"type":"USER_INPUT","source":"USER_EXPLICIT","step_index":6,"content":"foo","content":"bar"}`,
	)
	out, _ := parseTranscript(raw, "test", nil, "", false)
	if out.Stats != (source.CollectStats{LinesSeen: 7, BadLines: 3, Events: 2}) ||
		len(out.Events) != 2 || out.Events[0].RecordID != "2" || out.Events[1].RecordID != "4" {
		t.Fatalf("typed serde matching differs: %+v", out)
	}
}

func doneStep(index uint64, kind, src, name string, fields map[string]any) map[string]any {
	m := map[string]any{"type": kind, "source": src, "status": "DONE", "step_index": index, "created_at": transcriptTestUTC}
	if name != "" {
		m["model"] = name
	}
	for k, v := range fields {
		m[k] = v
	}
	return m
}

func selectStep(index uint64, body string) map[string]any {
	return map[string]any{"type": "USER_INPUT", "source": "USER_EXPLICIT", "step_index": index, "content": body}
}

func transcriptTestBytes(t *testing.T, rows ...any) []byte {
	t.Helper()
	var chunks [][]byte
	for _, row := range rows {
		if text, ok := row.(string); ok {
			chunks = append(chunks, []byte(text))
			continue
		}
		v, err := json.Marshal(row)
		if err != nil {
			t.Fatal(fmt.Errorf("make synthetic transcript: %w", err))
		}
		chunks = append(chunks, v)
	}
	return bytes.Join(chunks, []byte("\n"))
}
