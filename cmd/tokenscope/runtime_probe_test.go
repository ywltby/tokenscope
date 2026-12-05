//go:build windows && acceptance

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestRuntimeProbeUsesCheckedBarrierAndStopsWithContext(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	cfg, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOKENSCOPE_ACCEPTANCE_TEST_CASE", "pricing-view-gate")
	p, err := newRuntimeProbe(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	hold := filepath.Join(root, "pricing-view-hold")
	if err := os.WriteFile(hold, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	if err := p.wait(ctx, "pricing-view-hold", "pricing_view_waiting"); err == nil {
		t.Fatal("read did not wait for the isolated hold")
	}
	if err := os.Rename(hold, filepath.Join(root, "holding")); err != nil {
		t.Fatal(err)
	}
	if err := p.wait(t.Context(), "pricing-view-hold", "pricing_view_waiting"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOKENSCOPE_ACCEPTANCE_TEST_CASE", "not-a-scenario")
	if _, err := newRuntimeProbe(&cfg); err == nil {
		t.Fatal("unknown scenario hook permitted")
	}
}
