//go:build acceptance

package main

import (
	"fmt"
	"os"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

func newRuntimeProbe(cfg *acceptance.Config) (*runtimeProbe, error) {
	p := &runtimeProbe{cfg: cfg}
	if cfg == nil {
		return p, nil
	}
	p.name = os.Getenv("TOKENSCOPE_ACCEPTANCE_TEST_CASE")
	switch p.name {
	case "", "settings-probe", "source-status-error", "pricing-view-gate", "pricing-status-error", "expired-query", "popover-edges", "chart-transition", "visual-frame":
		return p, nil
	default:
		return nil, fmt.Errorf("unknown isolated test case %q", p.name)
	}
}
