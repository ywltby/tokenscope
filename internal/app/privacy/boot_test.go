package privacy

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/settings"
)

func TestBootStallRecoveryIgnoresLateOldConsent(t *testing.T) {
	oldRead, finishOldRead := make(chan struct{}), make(chan struct{})
	var reads, inits atomic.Int32
	runtime := 7
	gate := NewGate(Options[int]{Initialize: func(context.Context) (*int, error) {
		if inits.Add(1) == 1 {
			return nil, errors.New("main view failed to load")
		}
		return &runtime, nil
	}})
	gate.readConsent = func() (settings.ConsentState, error) {
		if reads.Add(1) == 1 {
			close(oldRead)
			<-finishOldRead
			return settings.ConsentStaleRevision, nil
		}
		return settings.ConsentGranted, nil
	}

	late := make(chan Snapshot, 1)
	go func() {
		state, _ := gate.Bootstrap(t.Context())
		late <- state
	}()
	<-oldRead
	if s := gate.Snapshot(); s.Phase != Checking {
		t.Fatalf("checking state = %+v", s)
	}
	if s, err := gate.RetryBootstrap(t.Context()); s.Phase != BlockedError || err == nil || inits.Load() != 1 {
		t.Fatalf("stalled bootstrap retry = %+v %v, init calls %d", s, err, inits.Load())
	}
	if s, err := gate.RetryBootstrap(t.Context()); s.Phase != Ready || err != nil || inits.Load() != 2 {
		t.Fatalf("reload after main load failure = %+v %v, init calls %d", s, err, inits.Load())
	}
	close(finishOldRead)
	<-late
	if b, err := gate.RequireBusiness(); b != &runtime || err != nil || gate.Snapshot().Phase != Ready {
		t.Fatalf("late stale response revoked business: %v %v %+v", b, err, gate.Snapshot())
	}
}
