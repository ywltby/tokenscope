package history

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
)

func TestPortCodexModelRevisionPreservesCurrentWhileCorrectingOldPeer(t *testing.T) {
	db, ctx := openFixtureHistory(t)
	q := sqlcgen.New(db.reader)
	current := codexModelWrite("current-a", "model-a")
	old := codexModelWrite("old-a", "model-a")
	oldSession := "synthetic-eligible-old-session"
	old.SessionID = &oldSession
	old.Aliases[0].Value = oldSession + "|model-a|80|10|0|20"
	if _, err := db.WriteCollected(ctx, []EventWrite{current, old}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE usage_events SET parser_revision=1 WHERE event_key='old-a'"); err != nil {
		t.Fatal(err)
	}
	oldID, err := q.FindEventByKey(ctx, old.EventKey)
	if err != nil {
		t.Fatal(err)
	}
	currentID, err := q.FindEventByKey(ctx, current.EventKey)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := func(id int64) sqlcgen.UsageEvent {
		t.Helper()
		found, err := q.GetEvent(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	beforeCurrent, beforeOld := snapshot(currentID), snapshot(oldID)
	currentB := codexModelWrite("current-b", "model-b")
	oldB := codexModelWrite("old-b", "model-b")
	oldB.SessionID = &oldSession
	oldB.Aliases[0].Value = strings.Replace(oldB.Aliases[0].Value, *current.SessionID, oldSession, 1)
	written, err := db.WriteCollected(ctx, []EventWrite{currentB, oldB}, nil)
	if err != nil || written.Inserted != 1 || written.ModelsCorrected != 1 || written.AmbiguousModels != 0 {
		t.Fatalf("current protection negated old correction or wrote extra facts: %+v / %v", written, err)
	}
	if after := snapshot(currentID); !reflect.DeepEqual(after, beforeCurrent) {
		t.Fatalf("current parser A was unexpectedly corrected: before=%+v after=%+v", beforeCurrent, after)
	}
	want := beforeOld
	want.ModelRaw, want.ModelIdentity, want.ParserRevision = oldB.ModelRaw, oldB.ModelIdentity, ParserRevision
	if after := snapshot(oldID); !reflect.DeepEqual(after, want) {
		t.Fatalf("eligible old peer did not receive isolated model correction: want=%+v got=%+v", want, after)
	}
	n, err := db.EventCountOf(ctx, current.App)
	if err != nil || n != 3 {
		t.Fatalf("current A,B and corrected old B expected (observed %d): %v", n, err)
	}
}
