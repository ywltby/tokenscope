//go:build windows && acceptance

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestSettingsProbeReleaseKeepsOriginalFailure(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	cfg, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	p := &runtimeProbe{name: "settings-probe", cfg: &cfg}
	for _, name := range []string{"settings-read-fail", "settings-read-hold"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := func() (settings.Settings, error) { return settings.Settings{}, nil }
	blocked, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if _, err := p.settingsLoad(blocked, base)(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("read did not stay blocked until release: %v", err)
	}
	// The reader can still be validating the hold marker on Windows.
	// Signal completion without renaming that file out from under it.
	if err := os.WriteFile(filepath.Join(root, "settings-read-hold-released"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	if _, err := p.settingsLoad(ctx, base)(); err == nil || !strings.Contains(err.Error(), "Synthetic settings read failure") {
		t.Fatalf("released read lost its captured failure: %v", err)
	}
}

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
	if err := os.WriteFile(hold+"-released", nil, 0600); err != nil {
		t.Fatal(err)
	}
	released, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	if err := p.wait(released, "pricing-view-hold", "pricing_view_waiting"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(hold+"-released", filepath.Join(root, "first-release")); err != nil {
		t.Fatal(err)
	}
	if err := p.wait(ctx, "pricing-view-hold", "pricing_view_waiting"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("re-armed price read did not wait: %v", err)
	}
	t.Setenv("TOKENSCOPE_ACCEPTANCE_TEST_CASE", "not-a-scenario")
	if _, err := newRuntimeProbe(&cfg); err == nil {
		t.Fatal("unknown scenario hook permitted")
	}
}
