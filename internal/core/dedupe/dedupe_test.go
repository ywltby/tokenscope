package dedupe_test

import (
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/dedupe"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func event(tag string, app model.AgentKind, session, record, file string, line uint64, second int64, input uint64) model.UsageEvent {
	return model.UsageEvent{
		TS: time.Unix(second, 0).UTC(), Agent: app, Model: "raw-model", SessionID: session,
		Project: tag, RecordID: record, SourcePath: file, Line: line, InputTokens: input,
	}
}

func strong(tag, session, response, file string, line uint64, second int64) model.UsageEvent {
	ev := event(tag, model.Codex, session, response, file, line, second, 20)
	ev.CodexResponse = &model.CodexResponseIdentity{ThreadID: session, ResponseID: response}
	return ev
}

func projects(events []model.UsageEvent) []string {
	var out []string
	for _, ev := range events {
		out = append(out, ev.Project)
	}
	return out
}

func TestCrossRootStrongAndWeakFamiliesUseExactAgentRules(t *testing.T) {
	weak := event("weak first", model.Codex, "s", "ignored by weak key", "synthetic/root2/a.jsonl", 2, 8, 20)
	weakReplay := event("weak replay", model.Codex, "s", "", "synthetic/root1/z.jsonl", 1, 10, 20)
	weakOther := event("weak other raw model", model.Codex, "s", "", "synthetic/root1/z.jsonl", 2, 10, 20)
	weakOther.Model = "RAW-MODEL"
	weakOtherBuckets := event("weak other four buckets", model.Codex, "s", "", "synthetic/root1/z.jsonl", 3, 10, 18)
	weakOtherBuckets.CacheWriteTokens = 2

	input := []model.UsageEvent{
		event("claude early", model.ClaudeCode, "s", "m1", "synthetic/root1/z.jsonl", 99, 1, 100),
		weakReplay,
		strong("response one replay", "s", "r1", "synthetic/root1/a.jsonl", 1, 11),
		strong("response two equal tokens", "s", "r2", "synthetic/root1/a.jsonl", 2, 11),
		event("workbuddy early", model.WorkBuddy, "s", "m1", "synthetic/root1/a.jsonl", 2, 1, 20),
		event("workbuddy ai early", model.WorkBuddyAI, "s", "m1", "synthetic/root1/a.jsonl", 2, 1, 30),
		weak,
		event("claude later", model.ClaudeCode, "s", "m1", "synthetic/root2/a.jsonl", 1, 2, 5),
		strong("response one first", "s", "r1", "synthetic/root2/b.jsonl", 2, 7),
		weakOther,
		strong("same response id another thread", "other-thread", "r1", "synthetic/root2/b.jsonl", 3, 7),
		event("workbuddy later", model.WorkBuddy, "s", "m1", "synthetic/root2/a.jsonl", 1, 3, 6),
		event("workbuddy ai later", model.WorkBuddyAI, "s", "m1", "synthetic/root2/a.jsonl", 1, 4, 8),
		weakOtherBuckets,
	}
	before := slices.Clone(input)
	got := dedupe.Events(input)
	want := []string{"response two equal tokens", "weak first", "claude later", "response one first", "weak other raw model", "same response id another thread", "workbuddy later", "workbuddy ai later", "weak other four buckets"}
	if !slices.Equal(projects(got.Events), want) || !reflect.DeepEqual(input, before) {
		t.Fatalf("retained=%v or input changed, want %v", projects(got.Events), want)
	}
	wantDrops := []dedupe.DropCount{
		{Agent: model.ClaudeCode, Count: 1}, {Agent: model.Codex, Count: 2},
		{Agent: model.WorkBuddy, Count: 1}, {Agent: model.WorkBuddyAI, Count: 1},
	}
	if !slices.Equal(got.Dropped, wantDrops) || len(got.Copies) != 0 || len(got.AntigravityObservations) != 0 {
		t.Fatalf("dedupe evidence or counts: %+v", got)
	}
}

func TestSameInstantTotalsAndSourceTieBreaksAreDeterministic(t *testing.T) {
	for _, tc := range []struct {
		app  model.AgentKind
		want string
	}{
		{model.ClaudeCode, "larger raw path"}, {model.WorkBuddy, "larger raw path"},
		{model.WorkBuddyAI, "larger raw path"}, {model.Codex, "larger raw path"},
		{model.AntigravityCLI, "larger formatted native key"},
	} {
		b := event("larger raw path", tc.app, "same", "same", "synthetic/a0", 9, 5, 40)
		a := event("larger formatted native key", tc.app, "same", "same", "synthetic/a", 10, 5, 40)
		small := event("smaller four bucket total", tc.app, "same", "same", "synthetic/z", 999, 5, 39)
		if tc.app == model.Codex {
			// Strong evidence permits a total mismatch between observations.
			id := &model.CodexResponseIdentity{ThreadID: "same", ResponseID: "same"}
			a.CodexResponse, b.CodexResponse, small.CodexResponse = id, id, id
		}
		for _, input := range [][]model.UsageEvent{{b, a, small}, {small, a, b}} {
			got := dedupe.Events(input)
			if !slices.Equal(projects(got.Events), []string{tc.want}) || !slices.Equal(got.Dropped, []dedupe.DropCount{{Agent: tc.app, Count: 2}}) {
				t.Errorf("app %s selection=%v drops=%v", tc.app, projects(got.Events), got.Dropped)
			}
		}
	}
	a := event("exact overflowing total", model.ClaudeCode, "s", "r", "synthetic/a", 1, 1, math.MaxUint64)
	a.OutputTokens = 1
	b := event("smaller nonoverflowing total", model.ClaudeCode, "s", "r", "synthetic/z", 1, 1, math.MaxUint64)
	if got := dedupe.Events([]model.UsageEvent{b, a}); !slices.Equal(projects(got.Events), []string{"exact overflowing total"}) {
		t.Errorf("saturated total broke exact comparator: %v", projects(got.Events))
	}
}

func TestClaudeWinnerComparesLineNumbersNumerically(t *testing.T) {
	nine := event("nine", model.ClaudeCode, "s", "m", "z", 9, 0, 2)
	nine.OutputTokens = 8
	ten := event("ten", model.ClaudeCode, "s", "m", "z", 10, 0, 7)
	ten.OutputTokens = 3
	earlierFile := event("earlier", model.ClaudeCode, "s", "m", "a", 100, 0, 10)
	for _, events := range [][]model.UsageEvent{{nine, ten, earlierFile}, {earlierFile, ten, nine}} {
		got := dedupe.Events(events)
		if len(got.Events) != 1 || got.Events[0].Project != "ten" {
			t.Fatalf("winner %+v", got.Events)
		}
	}
}

func TestClaudeCopyKeepsExactEvidenceAfterWithinSessionTerminalSelection(t *testing.T) {
	copyOf := func(tag, session, file string, line uint64, second int64) model.UsageEvent {
		e := event(tag, model.ClaudeCode, session, "copied", file, line, second, 20)
		e.ClaudeCopy = &model.ClaudeCopyEvidence{RequestID: "request", UUID: "message"}
		e.CacheWriteTokens = 4
		return e
	}
	copySide := copyOf("copy evidence", "z-session", "synthetic/z", 3, 20)
	repOld := copyOf("old stream", "a-session", "synthetic/a", 2, 10)
	rep := copyOf("stable copy representative", "a-session", "synthetic/a", 3, 20)
	contradictory := copyOf("contradictory split evidence", "b-session", "synthetic/b", 3, 20)
	contradictory.CacheWriteSplitKnown = true
	contradictory.CacheWrite5m = 4
	plain := copyOf("missing copy evidence", "c-session", "synthetic/c", 3, 20)
	plain.ClaudeCopy = nil
	before := event("retained independent", model.WorkBuddy, "d", "e", "synthetic/w", 1, 13, 1)
	got := dedupe.Events([]model.UsageEvent{repOld, before, copySide, rep, contradictory, plain})
	want := []string{"retained independent", "stable copy representative", "contradictory split evidence", "missing copy evidence"}
	if !slices.Equal(projects(got.Events), want) || !slices.Equal(got.Dropped, []dedupe.DropCount{{Agent: model.ClaudeCode, Count: 2}}) {
		t.Fatalf("Claude retained=%v drops=%+v", projects(got.Events), got.Dropped)
	}
	if len(got.Copies) != 1 || got.Copies[0].KeptIndex != 1 || !reflect.DeepEqual(got.Copies[0].Event, copySide) {
		t.Fatalf("cross-session alias/origin evidence lost: %+v", got.Copies)
	}
	reordered := dedupe.Events([]model.UsageEvent{before, rep, copySide, repOld, plain, contradictory})
	if len(reordered.Copies) != 1 || reordered.Events[reordered.Copies[0].KeptIndex].Project != rep.Project {
		t.Fatalf("discovery order changed copy representative: %+v", reordered)
	}
}

func TestClaudeDistinctDelimiterBearingCopyEvidenceDoesNotMerge(t *testing.T) {
	a := event("request one", model.ClaudeCode, "s-a", "m|r", "synthetic/root1/a.jsonl", 1, 42, 5)
	b := event("request two", model.ClaudeCode, "s-b", "m", "synthetic/root2/b.jsonl", 1, 42, 5)
	c := event("request three", model.ClaudeCode, "s-c", "m", "synthetic/root3/c.jsonl", 1, 42, 5)
	a.ClaudeCopy = &model.ClaudeCopyEvidence{RequestID: "q", UUID: "u"}
	b.ClaudeCopy = &model.ClaudeCopyEvidence{RequestID: "r|q", UUID: "u"}
	c.ClaudeCopy = &model.ClaudeCopyEvidence{RequestID: "r", UUID: "q|u"}
	for _, input := range [][]model.UsageEvent{{a, b, c}, {c, b, a}} {
		got := dedupe.Events(input)
		if !reflect.DeepEqual(got.Events, input) || len(got.Copies) != 0 || len(got.Dropped) != 0 {
			t.Fatalf("distinct Claude tuples with delimiter turned into copies: retained=%v copies=%+v drops=%v",
				projects(got.Events), got.Copies, got.Dropped)
		}
	}
}

func TestAntigravityOnlyCurrentLosingFileObservationsRetainedForHistory(t *testing.T) {
	olderLine := event("superseded in same file", model.AntigravityCLI, "s", "step", "synthetic/root1/a.jsonl", 10, 100, 1000)
	fileCurrent := event("latest local observation", model.AntigravityCLI, "s", "step", "synthetic/root1/a.jsonl", 11, 90, 3)
	firstTiedLine := event("same-line superseded", model.AntigravityCLI, "s", "step", "synthetic/root2/b.jsonl", 5, 94, 15)
	secondTiedLine := event("global winner", model.AntigravityCLI, "s", "step", "synthetic/root2/b.jsonl", 5, 91, 12)
	otherStep := event("different step", model.AntigravityCLI, "s", "other-step", "synthetic/root2/b.jsonl", 6, 93, 20)
	thirdFile := event("third directory current", model.AntigravityCLI, "s", "step", "synthetic/root3/c.jsonl", 9, 91, 3)
	result := dedupe.Events([]model.UsageEvent{olderLine, otherStep, firstTiedLine, fileCurrent, thirdFile, secondTiedLine})
	if !slices.Equal(projects(result.Events), []string{"different step", "global winner"}) ||
		!slices.Equal(projects(result.AntigravityObservations), []string{"latest local observation", "third directory current"}) ||
		!slices.Equal(result.Dropped, []dedupe.DropCount{{Agent: model.AntigravityCLI, Count: 4}}) {
		t.Fatalf("Antigravity grouped=%v current losing=%v dropped=%+v", projects(result.Events), projects(result.AntigravityObservations), result.Dropped)
	}
}

func TestEmptyDedupeReportsNothing(t *testing.T) {
	got := dedupe.Events(nil)
	if len(got.Events) != 0 || len(got.Dropped) != 0 || len(got.Copies) != 0 || len(got.AntigravityObservations) != 0 {
		t.Fatalf("empty dedupe: %+v", got)
	}
}

func TestQoderAndQoderCNPreserveDistinctLedgerObservations(t *testing.T) {
	q1 := event("q1", model.Qoder, "s1", "s0", "synthetic/qoder/a/s1/state.json", 0, 10, 100)
	q2 := event("q2", model.Qoder, "s1", "s0", "synthetic/qoder/b/s1/state.json", 0, 11, 200)
	cn := event("cn", model.QoderCN, "s1", "s0", "synthetic/qoder-cn/a/s1/state.json", 0, 12, 300)
	got := dedupe.Events([]model.UsageEvent{q1, q2, cn})
	if len(got.Events) != 3 || len(got.Dropped) != 0 {
		t.Fatalf("Qoder observations should pass through for history session arbitration: events=%d dropped=%v", len(got.Events), got.Dropped)
	}
}
