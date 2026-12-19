package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/netproxy"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

func TestPricingUsesOneProxySnapshotPerSync(t *testing.T) {
	type key struct{}
	r, _ := resourcesFor(t)
	calls := 0
	var setupErr error
	r.deps.PricingContext = func(ctx context.Context) (context.Context, error) {
		calls++
		return context.WithValue(ctx, key{}, calls), setupErr
	}
	var dev, router int
	r.deps.SyncModelsDev = func(ctx context.Context) (modelsdev.SyncReport, error) {
		dev = ctx.Value(key{}).(int)
		return modelsdev.SyncReport{}, nil
	}
	r.deps.SyncOpenRouter = func(ctx context.Context) (openrouter.SyncReport, error) {
		router = ctx.Value(key{}).(int)
		return openrouter.SyncReport{}, nil
	}
	r.deps.ReadPricingStatus = func(context.Context) (pricing.PricingStatus, error) { return pricing.PricingStatus{}, nil }
	for i := 1; i <= 2; i++ {
		resourceWait(t, r.SyncPricing())
		if dev != i || router != i || calls != i {
			t.Fatalf("settings reads %d, requests %d %d", calls, dev, router)
		}
	}
	setupErr = errors.New("settings unavailable")
	resourceWait(t, r.SyncPricing())
	s := r.PricingSnapshot()
	if calls != 3 || dev != 2 || router != 2 || s.Syncing || len(s.SyncOutcomes) != 2 ||
		s.SyncOutcomes[0].Err != setupErr || s.SyncOutcomes[1].Err != setupErr {
		t.Fatal(calls, dev, router, s)
	}
}

func TestProxyWriteFailureRetainsSettledMode(t *testing.T) {
	fail := errors.New("cannot save")
	s := settings.Default()
	s.Proxy = netproxy.Config{Mode: netproxy.Direct}
	c := NewSettingsController(SettingsDeps{
		Load: func() (settings.Settings, error) { return s, nil },
		Save: func(func(*settings.Settings) error) error { return fail },
	})
	<-c.Refresh()
	if c.SetProxy(netproxy.Config{Mode: netproxy.Manual, Address: "bad"}) != nil {
		t.Fatal("accepted invalid address")
	}
	done := c.SetProxy(netproxy.Config{Mode: netproxy.Manual, Address: "https://localhost:443"})
	resourceWait(t, done)
	if got := c.Snapshot().Proxy; got.Err != fail || got.Value != s.Proxy || got.Saving || !got.Known {
		t.Fatalf("%+v", got)
	}
}
