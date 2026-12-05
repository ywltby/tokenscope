package controller_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/query"
)

type migratingBackend struct {
	queryCalls
	target string
}

func (b *migratingBackend) QueryEventsWithLegacyModel(ctx context.Context, id string, f query.EventFilter) (query.EventList, error) {
	if f.Model == nil || *f.Model != "old-model" {
		return query.EventList{}, fmt.Errorf("invalid legacy input: %v", f.Model)
	}
	f.Model = &b.target
	out, err := b.queryCalls.QueryEvents(ctx, id, f)
	out.ModelFilterMigration = &query.ModelFilterMigration{From: "old-model", To: &b.target}
	return out, err
}
func (b *migratingBackend) QueryEvents(ctx context.Context, id string, f query.EventFilter) (query.EventList, error) {
	if f.Model == nil || *f.Model != b.target {
		return query.EventList{}, fmt.Errorf("unmigrated continuation: %v", f.Model)
	}
	return b.queryCalls.QueryEvents(ctx, id, f)
}
func TestLegacyModelMigrationFeedsContinuation(t *testing.T) {
	old := "old-model"
	b := &migratingBackend{target: "group-key"}
	c := controller.New(controller.Deps{Context: t.Context(), Query: b, Initial: controller.QuerySpec{LegacyModel: true, Events: query.EventFilter{Model: &old}}})
	defer c.Close()
	awaitController(t, c.Refresh(controller.RefreshFilter))
	awaitController(t, c.LoadMore())
	s := c.Snapshot()
	if s.EventsError != nil || len(s.Events.Rows) != 2 {
		t.Fatalf("migration did not preserve paging: %+v", s)
	}
}
