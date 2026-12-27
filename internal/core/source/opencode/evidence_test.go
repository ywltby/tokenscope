package opencode

import (
	"errors"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestStepMirrorsAndIndependentRetries(t *testing.T) {
	path, db := fixture(t)
	msg := data(tk(5, 2, 1, 0, 0))
	exec(t, db, "INSERT INTO session_message VALUES('a','s','assistant',1,10,32,?)", msg)
	start := `{"sessionID":"s","assistantMessageID":"a","started":10,"model":{"id":"raw","variant":"medium"}}`
	terminal := `{"sessionID":"s","assistantMessageID":"a","tokens":` + tk(5, 2, 1, 0, 0) + `}`
	exec(t, db, "INSERT INTO event VALUES('p','s',1,10,'session.step.started.1',?)", start)
	exec(t, db, "INSERT INTO event VALUES('e1','s',2,15,'session.step.failed.1',?)", terminal)
	exec(t, db, "INSERT INTO event VALUES('q','s',3,20,'session.step.started.1',?)", strings.Replace(start, ":10", ":20", 1))
	exec(t, db, "INSERT INTO event VALUES('e2','s',4,32,'session.step.ended.1',?)", terminal)
	exec(t, db, "INSERT INTO event VALUES('orphan','s',5,33,'session.step.ended.1',?)", strings.Replace(terminal, `"sessionID":"s"`, `"sessionID":"x"`, 1))
	r := read(t, path)
	if len(r.Events) != 2 || r.Stats.BadLines != 1 || r.Events[0].RecordID != "m:a" || r.Events[1].RecordID != "s:e1" || r.Events[1].TS.UnixMilli() != 10 || r.Events[0].TS.UnixMilli() != 20 || r.Events[1].RequestSettings.ReasoningEffort != "medium" {
		t.Fatalf("%+v %+v", r.Events, r.Stats)
	}
	for _, limits := range [][2]int{{1, 100000}, {10, 10}} {
		if result, err := Read(t.Context(), path, "", limits[0], int64(limits[1])); !errors.Is(err, ErrLimit) || len(result.Events) != 0 {
			t.Fatalf("limit %v: %+v %v", limits, result, err)
		}
	}
}

func TestV1LegacyReasoningAndProject(t *testing.T) {
	path, db := fixture(t)
	exec(t, db, "ALTER TABLE session ADD COLUMN version TEXT;UPDATE session SET version='1.3.0'")
	for id, total := range map[string]string{"included": "8", "separate": "9", "uncertain": "10"} {
		v := `{"role":"assistant","time":{"created":12,"completed":30},"modelID":"unknown","variant":"custom","path":{"cwd":"C:/proj/sub"},"tokens":{"input":3,"output":5,"reasoning":1,"cache":{"read":0,"write":0},"total":` + total + `}}`
		exec(t, db, "INSERT INTO message VALUES(?,'s',10,30,?)", id, v)
	}
	r := read(t, path)
	if len(r.Events) != 2 || !r.Unattributed || r.Events[0].OutputTokens != 5 || r.Events[1].OutputTokens != 6 {
		t.Fatalf("%+v", r)
	}
	for _, e := range r.Events {
		if e.Project != "C:/proj" || e.TS.UnixMilli() != 12 || e.ModelMissing || e.Model != "unknown" || e.RequestSettings != (model.RequestSettings{}) {
			t.Fatal(e)
		}
	}
}

func TestEarlyV2AndSchemaGuard(t *testing.T) {
	path, db := fixture(t)
	exec(t, db, "DROP TABLE session_v2; DROP TABLE message; DROP TABLE event")
	exec(t, db, "INSERT INTO session_message VALUES('a','s','assistant',1,13,30,?)", data(tk(1, 1, 1, 1, 1)))
	if got := read(t, path); len(got.Events) != 1 {
		t.Fatalf("%+v", got)
	}
	exec(t, db, "ALTER TABLE session_message RENAME TO hidden;CREATE VIEW session_message AS SELECT * FROM hidden")
	if _, err := Read(t.Context(), path, "", MaxEvents, MaxBytes); !errors.Is(err, ErrSchema) {
		t.Fatal(err)
	}
}

func TestForkBoundaryOverridesEqualMillisecond(t *testing.T) {
	path, db := fixture(t)
	for _, q := range []string{"INSERT INTO session_message VALUES('a','s','assistant',1,100,101,?)", "INSERT INTO session_message VALUES('copy','f','assistant',1,100,101,?)", "INSERT INTO session_message VALUES('own','f','assistant',2,100,101,?)"} {
		exec(t, db, q, data(tk(5, 2, 1, 0, 0)))
	}
	r := read(t, path)
	if len(r.Events) != 2 || r.Stats.SkippedSynthetic != 1 {
		t.Fatalf("%+v", r)
	}
}
