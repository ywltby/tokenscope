//go:build acceptance

package charts

import (
	"os"
	"sync/atomic"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
)

var chartPaintRecorded atomic.Bool

func interiorChartPaint(progress, before, painted, target float32) bool {
	const separation = 0.05
	lo, hi := min(before, target), max(before, target)
	return progress > 0 && progress < 1 && lo >= 0 && hi <= 1e6 &&
		painted > lo+separation && painted < hi-separation
}

func observeChartPaint(by aggregate.GroupBy, revision string, progress float32) chartPaintObserver {
	if by != aggregate.ByModel || revision == "" || progress <= 0 || progress >= 1 ||
		chartPaintRecorded.Load() || os.Getenv("TOKENSCOPE_ACCEPTANCE_TEST_CASE") != "chart-transition" {
		return nil
	}
	return func(before, painted, target float32) {
		if interiorChartPaint(progress, before, painted, target) && chartPaintRecorded.CompareAndSwap(false, true) {
			// FillRadii has already received the actual segment geometry.
			// The eventual trace I/O must never delay the native paint path.
			go func() {
				_ = acceptance.Record("chart_transition_painted", map[string]any{
					"dimension": string(by), "revision": revision, "progress": progress,
					"before": before, "painted": painted, "target": target, "unit": "content_dip",
					"operation": "FillRadii",
				})
			}()
		}
	}
}
