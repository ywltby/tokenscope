package controller_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/app/controller"
)

func TestTimeWindowAdvancePreservesPagedQuery(t *testing.T) {
	c := controller.New(controller.Deps{Context: t.Context(), Query: &queryCalls{}})
	t.Cleanup(c.Close)
	awaitController(t, c.Refresh(controller.RefreshFilter))
	awaitController(t, c.LoadMore())
	old := c.Snapshot()
	if d := c.NotifyClockAdvanced(); d != nil {
		t.Fatal("clock advance replaced a paged query")
	}
	next := c.Snapshot()
	if !next.RefreshHint || !next.ClockHint || next.Query.QueryID != old.Query.QueryID || len(next.Events.Rows) != len(old.Events.Rows) {
		t.Fatalf("clock advance discarded paging or hint: old=%+v new=%+v", old, next)
	}
	awaitController(t, c.Refresh(controller.RefreshManual))
	if next := c.Snapshot(); next.RefreshHint || next.ClockHint {
		t.Fatalf("manual refresh left clock hint: %+v", next)
	}
}
