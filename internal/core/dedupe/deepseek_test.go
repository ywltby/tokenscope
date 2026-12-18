package dedupe_test

import (
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/dedupe"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestDeepSeekRank(t *testing.T) {
	a := model.UsageEvent{Agent: model.DeepSeekHarness, SessionID: "s", RecordID: `["slot",1,2,0]`, Model: "m", SourcePath: "a", InputTokens: 80, TS: time.UnixMilli(2)}
	if k, v, ok := a.NativeIdentity(); !ok || k != "dsh-slot" || v != `["s",1,2,0]` {
		t.Errorf("alias %s %s %v", k, v, ok)
	}
	b := a
	b.InputTokens = 0
	b.SourcePath = "b"
	for _, tc := range []struct {
		ts      int64
		attempt bool
		want    string
	}{{1, false, "a"}, {2, false, "a"}, {3, false, "b"}, {3, true, "a"}} {
		b.TS = time.UnixMilli(tc.ts)
		b.DSHAttempt = tc.attempt
		for _, batch := range [][]model.UsageEvent{{a, b}, {b, a}} {
			r := dedupe.Events(batch)
			if len(r.Events) != 1 || r.Events[0].SourcePath != tc.want {
				t.Fatalf("ranking %+v: %+v", tc, r.Events)
			}
		}
	}
	a.RecordID = `["compact","id|1"]`
	if k, v, ok := a.NativeIdentity(); !ok || k != "dsh-compaction" || v != `["s","id|1"]` {
		t.Errorf("alias %s %s %v", k, v, ok)
	}
}
