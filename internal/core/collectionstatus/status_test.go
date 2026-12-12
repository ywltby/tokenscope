package collectionstatus

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestIdleSnapshotIsPureAndWireStable(t *testing.T) {
	tracker := New()
	want := Status{Phase: Idle}
	if s := tracker.Snapshot(); !reflect.DeepEqual(s, want) || !reflect.DeepEqual(s, tracker.Snapshot()) {
		t.Fatalf("idle snapshot = %+v", s)
	}
	raw, err := json.Marshal(want)
	const expected = "{\"revision\":0,\"runId\":0,\"phase\":\"idle\",\"trigger\":null,\"latestGeneration\":null,\"changed\":false,\"hasWarnings\":false,\"lastCompletedAt\":null,\"error\":null}"
	if err != nil || string(raw) != expected {
		t.Fatalf("status wire %s, error %v, want %s", raw, err, expected)
	}
}

func TestTrueStartSuccessFailureAndDeferredClose(t *testing.T) {
	start := time.Date(2026, 12, 4, 2, 3, 4, 123, time.UTC)
	now := start
	tracker := NewWithClock(func() time.Time { return now })
	first := tracker.BeginRun(Startup)
	running := tracker.Snapshot()
	if running.Revision != 1 || running.RunID != 1 || running.Phase != Running ||
		running.Trigger == nil || *running.Trigger != Startup || running.LatestGeneration != nil ||
		running.LastCompletedAt != nil || running.Changed || running.HasWarnings || running.Error != nil {
		t.Fatalf("first start = %+v", running)
	}
	first.FinishSuccess(42, true, true)
	first.Close()
	done := tracker.Snapshot()
	if done.Phase != Succeeded || done.RunID != 1 || done.Revision != 2 ||
		done.LatestGeneration == nil || *done.LatestGeneration != 42 || !done.Changed ||
		!done.HasWarnings || done.Error != nil || done.LastCompletedAt == nil ||
		*done.LastCompletedAt != "2026-12-04T02:03:04.000000123Z" {
		t.Fatalf("success = %+v", done)
	}
	now = start.Add(time.Second)
	second := tracker.BeginRun(Manual)
	s := tracker.Snapshot()
	if s.RunID != 2 || s.Revision != 3 || s.Trigger == nil || *s.Trigger != Manual || s.Changed ||
		s.HasWarnings || s.LastCompletedAt == nil || *s.LastCompletedAt != *done.LastCompletedAt ||
		s.LatestGeneration == nil || *s.LatestGeneration != 42 || s.Error != nil {
		t.Fatalf("running retains success, not transient flags: %+v", s)
	}
	second.FinishError("来源目录冲突（合成）")
	second.FinishSuccess(1000, true, true)
	second.Close()
	failed := tracker.Snapshot()
	if failed.Phase != Failed || failed.Revision != 4 || failed.RunID != 2 || failed.Changed ||
		failed.HasWarnings || failed.Error == nil || *failed.Error != "来源目录冲突（合成）" ||
		failed.LatestGeneration == nil || *failed.LatestGeneration != 42 ||
		failed.LastCompletedAt == nil || *failed.LastCompletedAt != "2026-12-04T02:03:05.000000123Z" {
		t.Fatalf("failed = %+v", failed)
	}
	func() {
		run := tracker.BeginRun(Auto)
		defer run.Close()
	}()
	if got := tracker.Snapshot(); got.Phase != Failed || got.Error == nil || *got.Error != "采集线程异常退出" ||
		got.RunID != 3 || got.Revision != 6 || got.LatestGeneration == nil || *got.LatestGeneration != 42 {
		t.Fatalf("uncompleted exit = %+v", got)
	}
}

func TestStaleRunCannotChangeCurrentStatus(t *testing.T) {
	tracker := New()
	old := tracker.BeginRun(Manual)
	current := tracker.BeginRun(Auto)
	old.FinishSuccess(99, true, false)
	old.Close()
	if got := tracker.Snapshot(); got.RunID != 2 || got.Revision != 2 || got.Phase != Running || got.LatestGeneration != nil {
		t.Fatalf("stale overwritten current: %+v", got)
	}
	current.FinishSuccess(100, false, false)
	if got := tracker.Snapshot(); got.RunID != 2 || got.Revision != 3 || got.Phase != Succeeded ||
		got.LatestGeneration == nil || *got.LatestGeneration != 100 {
		t.Fatalf("current terminal result = %+v", got)
	}
}

func TestObserverIsolationReentrantSnapshotAndUnsubscribe(t *testing.T) {
	tracker := New()
	unsubPanic := tracker.RegisterObserver(func(Status) { panic("synthetic observer panic") })
	defer unsubPanic()
	var revisions []uint64
	unsub := tracker.RegisterObserver(func(current Status) {
		if memory := tracker.Snapshot(); !reflect.DeepEqual(memory, current) {
			t.Errorf("observer ran before publishing: memory=%+v, callback=%+v", memory, current)
		}
		revisions = append(revisions, current.Revision)
		// A caller can mutate the DTO it received, but not tracker state or
		// the DTO delivered to the next callback.
		*current.Trigger = "synthetic mutation"
		if current.LatestGeneration != nil {
			*current.LatestGeneration = 999
		}
	})
	unsubSecond := tracker.RegisterObserver(func(checked Status) {
		if *checked.Trigger != Manual || checked.LatestGeneration != nil && *checked.LatestGeneration != 11 {
			t.Errorf("another observer mutated the status: %+v", checked)
		}
	})
	first := tracker.BeginRun(Manual)
	first.FinishSuccess(11, true, false)
	unsubSecond()
	unsub()
	unsub()
	second := tracker.BeginRun(Auto)
	second.FinishSuccess(12, false, false)
	if !slices.Equal(revisions, []uint64{1, 2}) {
		t.Fatalf("removed observer counts = %v", revisions)
	}
	last := tracker.Snapshot()
	*last.Trigger, *last.LatestGeneration = "caller mutation", 101
	if got := tracker.Snapshot(); *got.Trigger != Auto || *got.LatestGeneration != 12 {
		t.Fatalf("mutable snapshot escaped tracker: %+v", got)
	}
}

func TestSourceDiagnosticChangeIsTransientPrivateAndCopied(t *testing.T) {
	tracker := New()
	tracker.RegisterObserver(func(s Status) {
		if s.SourceDiagnosticsChange != nil {
			s.SourceDiagnosticsChange.Revision = 99
		}
	})
	want := SourceDiagnosticsChange{DataDir: "isolated fixture path", Revision: 7}
	in := want
	tracker.BeginRun(Auto).FinishSuccessWithSourceDiagnostics(23, false, false, &in)
	in.Revision = 99
	got := tracker.Snapshot()
	if got.Changed || got.LatestGeneration == nil || *got.LatestGeneration != 23 ||
		got.SourceDiagnosticsChange == nil || *got.SourceDiagnosticsChange != want {
		t.Fatalf("diagnostic-only success lost or aliased: %+v", got)
	}
	got.SourceDiagnosticsChange.Revision = 99
	if current := tracker.Snapshot(); *current.SourceDiagnosticsChange != want {
		t.Fatalf("snapshot changed its retained diagnostic revision: %+v", current)
	}
	raw, err := json.Marshal(got)
	got.SourceDiagnosticsChange = nil
	public, publicErr := json.Marshal(got)
	if err != nil || publicErr != nil || string(raw) != string(public) || strings.Contains(string(raw), want.DataDir) {
		t.Fatalf("process-only diagnostic change affected wire status: %s, %v/%v", raw, err, publicErr)
	}
	run := tracker.BeginRun(Manual)
	if s := tracker.Snapshot(); s.SourceDiagnosticsChange != nil {
		t.Fatalf("running notification carried previous diagnostic change: %+v", s)
	}
	run.Close()
	if s := tracker.Snapshot(); s.Phase != Failed || s.SourceDiagnosticsChange != nil {
		t.Fatalf("failed/cancelled run carried previous diagnostic change: %+v", s)
	}
	tracker.BeginRun(Manual).FinishSuccess(24, true, false)
	if s := tracker.Snapshot(); !s.Changed || s.SourceDiagnosticsChange != nil {
		t.Fatalf("unrelated successful run carried previous diagnostic change: %+v", s)
	}
}
