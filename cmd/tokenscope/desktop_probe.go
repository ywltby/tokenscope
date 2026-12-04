package main

import (
	"context"
	"sync/atomic"

	"github.com/egoist/mygo/ui"
)

type desktopProbe struct {
	zoom                float32
	firstConsentStalled bool
	edges               bool
}

func (p desktopProbe) apply(c *ui.Context) {
	if p.zoom != 0 && c.Zoom() != p.zoom {
		c.SetZoom(p.zoom)
	}
}

func (p desktopProbe) consentRead(ctx context.Context, next func(string) error) func(string) error {
	if !p.firstConsentStalled {
		return next
	}
	var used atomic.Bool
	return func(path string) error {
		if used.CompareAndSwap(false, true) {
			<-ctx.Done()
			return ctx.Err()
		}
		return next(path)
	}
}
