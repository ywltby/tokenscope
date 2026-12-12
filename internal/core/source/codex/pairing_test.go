package codex_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/codex"
)

func TestNewUsageRecordOwnsTheNextCount(t *testing.T) {
	const quota = `{"type":"event_msg","timestamp":"2026-07-17T16:02:00Z","payload":{"type":"token_count","info":null,"rate_limits":{}}}`
	const settings = `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"next"}}}`
	first := record("parent", "r1", usage)
	full, zero := count(countTS, usage), count(countTS, usageZero)
	weak := func(thread, response string) string {
		return strings.Replace(record(thread, response, usage), "same-turn", "next-turn", 1)
	}
	for _, tc := range []struct {
		name  string
		lines []string
		want  []uint64
		pairs int
	}{
		{"no response", []string{first, quota, settings, weak("stale-child", ""), full}, []uint64{2, 6}, 0},
		{"no thread", []string{first, quota, settings, weak("", "r2"), full}, []uint64{2, 6}, 0},
		{"both absent", []string{first, settings, weak("", ""), quota, full}, []uint64{2, 6}, 0},
		{"same turn", []string{first, settings, record("stale-child", "", usage), full}, []uint64{2, 5}, 0},
		{"compaction", []string{first, quota, settings, weak("", "r2"), zero, full}, []uint64{2, 5, 7}, 0},
		{"strong replacement", []string{first, quota, settings, weak("stale-child", "r2"), full}, []uint64{2, 5}, 0},
		{"no new record", []string{first, quota, settings, full}, []uint64{2}, 1},
		{"empty record", []string{first, quota, record("", "", usageZero), full}, []uint64{2}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := codex.Parse(input(tc.lines...), sourcePath)
			if err != nil || !reflect.DeepEqual(linesOf(got.Events), tc.want) || len(got.CodexQuotaPairs) != tc.pairs || got.Stats.BadLines != 0 {
				t.Fatalf("lines=%v, pairs=%d, stats=%+v / %v", linesOf(got.Events), len(got.CodexQuotaPairs), got.Stats, err)
			}
			if e := got.Events[0]; e.RecordID != "r1" || e.SessionID != "parent" || e.Model != "m" || e.CodexLegacyOrigin != nil {
				t.Fatalf("stale pairing or wrong parent: %+v", e)
			}
			for _, e := range got.Events[1:] {
				if e.SessionID != "stale-child" || e.Model != "next" || e.TokenCounts() != (model.TokenCounts{Input: 70, Output: 5, CacheRead: 20, CacheWrite: 10}) {
					t.Fatalf("wrong child observation: %+v", e)
				}
			}
		})
	}
}

func TestPlaceholderModelNeverReplacesUsableContext(t *testing.T) {
	const turn = `{"type":"turn_context","payload":{"model":"-._","cwd":"D:/next"}}`
	const setting = `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"-"}}}`
	out, err := codex.Parse(input(setting, count(countTS, usage), turn, record("parent", "r", usage), count(countTS, usage),
		meta, setting, count(countTS, usage), nextContext, count(countTS, usage), meta, count(countTS, usage)), sourcePath)
	if err != nil || len(out.Events) != 4 || out.Stats.BadLines != 0 || out.Stats.SkippedNoModel != 1 {
		t.Fatalf("model contexts %+v / %v", out, err)
	}
	for i, want := range []string{"m", "m", model.CodexUnknownModel, "new-model"} {
		if out.Events[i].Model != want {
			t.Errorf("event %d model %q, want %q", i, out.Events[i].Model, want)
		}
	}
	if e := out.Events[1]; e.Project != "D:/next" || e.RecordID != "r" {
		t.Fatalf("invalid model suppressed a valid turn boundary: %+v", e)
	}
}
