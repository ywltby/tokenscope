//go:build acceptance

package main

import (
	"context"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestAcceptanceZoomIsNativeAndDoesNotClaimAnOSDPI(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want float32
	}{{"1.5", 1.5}, {"2.0", 2}} {
		t.Setenv("TOKENSCOPE_ACCEPTANCE_ZOOM", tc.raw)
		p, err := readDesktopProbe()
		if err != nil || p.zoom != tc.want {
			t.Fatalf("probe %+v err=%v", p, err)
		}
		var seen float32
		tt := ui.NewTesterWith(func(c *ui.Context) {
			p.apply(c)
			seen = c.Zoom()
			ui.Box(c).Size(48, 32).Background(ui.RGB(20, 80, 120))
		}, 120, 80, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
		if seen != tc.want || tt.Image().Bounds().Dx() != 120 {
			t.Fatalf("zoom %.2f pixels=%v", seen, tt.Image().Bounds())
		}
	}
	t.Setenv("TOKENSCOPE_ACCEPTANCE_ZOOM", "4")
	if _, err := readDesktopProbe(); err == nil {
		t.Fatal("unbounded acceptance zoom accepted")
	}
}

func TestAcceptanceProbeCanStallOnlyTheFirstConsentRead(t *testing.T) {
	t.Setenv("TOKENSCOPE_ACCEPTANCE_BOOT_STALL", "1")
	p, err := readDesktopProbe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	turned := make(chan struct{}, 2)
	check := p.consentRead(ctx, func(string) error { turned <- struct{}{}; return nil })
	first := make(chan error, 1)
	go func() { first <- check("synthetic") }()
	select {
	case <-turned:
		t.Fatal("first check was not stalled")
	case <-time.After(50 * time.Millisecond):
	}
	if err := check("synthetic"); err != nil {
		t.Fatal(err)
	}
	if len(turned) != 1 {
		t.Fatalf("checks executed=%d", len(turned))
	}
	cancel()
	select {
	case err := <-first:
		if err == nil {
			t.Fatal("stalled check unexpectedly succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("stalled read did not stop")
	}
}
