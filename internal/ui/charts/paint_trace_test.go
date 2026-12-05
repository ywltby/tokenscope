//go:build acceptance

package charts

import (
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"testing"
)

func TestDrawTraceRequiresGeometryStrictlyBetweenFiniteEndpoints(t *testing.T) {
	for _, item := range []struct {
		progress, before, painted, target float32
		expected                          bool
	}{
		{0.5, 0, 20, 40, true},
		{0.5, 40, 20, 0, true},
		{1, 0, 20, 40, false},
		{0, 0, 20, 40, false},
		{0.5, 0, 0, 40, false},
		{0.5, 0, 40, 40, false},
		{0.5, 0, 42, 40, false},
		{0.5, 0, 0.001, 40, false},
	} {
		if got := interiorChartPaint(item.progress, item.before, item.painted, item.target); got != item.expected {
			t.Fatalf("unexpected acceptance trace for %+v: %v", item, got)
		}
	}
}

func TestDrawTraceObserverIsOnlyArmedForDesignatedRunningModelTransition(t *testing.T) {
	t.Setenv("TOKENSCOPE_ACCEPTANCE_TEST_CASE", "")
	if got := observeChartPaint("model", "query-a", .5); got != nil {
		t.Fatal("ordinary acceptance scenario armed the paint recorder")
	}
	t.Setenv("TOKENSCOPE_ACCEPTANCE_TEST_CASE", "chart-transition")
	for _, probe := range []struct {
		dimension aggregate.GroupBy
		revision  string
		progress  float32
	}{
		{"day", "query-a", .5},
		{"model", "", .5},
		{"model", "query-a", 0},
		{"model", "query-a", 1},
	} {
		if got := observeChartPaint(probe.dimension, probe.revision, probe.progress); got != nil {
			t.Fatalf("noneligible probe %+v armed the paint recorder", probe)
		}
	}
	if got := observeChartPaint("model", "query-a", .5); got == nil {
		t.Fatal("opted-in intermediate model progress did not arm the paint recorder")
	}
}
