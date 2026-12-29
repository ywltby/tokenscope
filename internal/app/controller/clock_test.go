package controller_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/app/controller"
)

func TestTimeWindowAdvanceRefreshesPagedQuery(t *testing.T) {
	f := &queryCalls{}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	t.Cleanup(c.Close)
	awaitController(t, c.Refresh(controller.RefreshFilter))
	awaitController(t, c.LoadMore())
	old := c.Snapshot()
	awaitController(t, c.NotifyClockAdvanced())
	next := c.Snapshot()
	if next.Query.QueryID != "2" || next.Summary.QueryID != "2" || next.Events.QueryID != "2" ||
		len(next.Events.Rows) != 2 || next.Events.Rows[1].Cursor == old.Events.Rows[1].Cursor {
		t.Fatalf("clock did not replace summary and both pages together: %+v", next)
	}
	awaitController(t, c.LoadMore())
	f.assertTrace(t, "begin 1 false", "summary 1", "events 1 first", "events 1 1:3",
		"begin 2 false", "summary 2", "events 2 first", "events 2 2:7", "release 1", "events 2 2:8")
}

func TestFailedRefreshOfLaterPageKeepsWholeSnapshot(t *testing.T) {
	f := &queryCalls{}
	c := controller.New(controller.Deps{Context: t.Context(), Query: f})
	defer c.Close()
	awaitController(t, c.Refresh(controller.RefreshFilter))
	awaitController(t, c.LoadMore())
	old := c.Snapshot()
	f.expire = true
	awaitController(t, c.NotifyClockAdvanced())
	s := c.Snapshot()
	if !s.QueryExpired || s.EventsError == nil || s.Query.QueryID != old.Query.QueryID ||
		s.Summary.QueryID != old.Query.QueryID || len(s.Events.Rows) != 2 || s.Events.Rows[1].Cursor != old.Events.Rows[1].Cursor {
		t.Fatalf("partial refresh leaked into dashboard: %+v", s)
	}
	f.expire = false
	awaitController(t, c.NotifyClockAdvanced())
	if s := c.Snapshot(); s.Query.QueryID != "3" || s.EventsError != nil || s.QueryExpired || len(s.Events.Rows) != 2 {
		t.Fatalf("did not restore paged results on retry: %+v", s)
	}
}
