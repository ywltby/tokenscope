//go:build !acceptance

package charts

import "github.com/ywltby/tokenscope/internal/core/aggregate"

func observeChartPaint(_ aggregate.GroupBy, _ string, _ float32) chartPaintObserver { return nil }
