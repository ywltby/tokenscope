// Package privacy keeps business composition behind the paired consent gate.
package privacy

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

const (
	Revision          = settings.PrivacyPolicyRevision
	BootstrapSlowTime = 10 * time.Second
)

type Phase uint8

const (
	Checking Phase = iota
	NeedsConsent
	SavingConsent
	Starting
	Ready
	BlockedError
	Exiting
)

var (
	ErrBusinessUnavailable = errors.New("business runtime requires current paired consent and a ready gate")
	ErrExiting             = errors.New("application is exiting")
	errReplaced            = errors.New("consent check superseded by a newer action")
)

type Snapshot struct {
	Phase         Phase
	Consent       settings.ConsentState
	Err           error
	CheckingSince time.Time
	Generation    uint64
}

type Options[T any] struct {
	SettingsPath string
	// CheckSettingsPath revalidates the consent path on each I/O attempt,
	// including after a long wait for the user's decision.
	CheckSettingsPath func(string) error
	// Initialize runs only after consent is read or saved, never during
	// construction. Its successful result is published exactly once.
	Initialize func(context.Context) (*T, error)
	// Invalidate must be safe to call off the UI thread.
	Invalidate func()
}

type operation struct {
	done   chan struct{}
	state  Snapshot
	err    error
	accept bool
}

// Gate never exposes an uninitialized business runtime. In particular,
// RequireBusiness performs no I/O and cannot trigger initialization.
type Gate[T any] struct {
	mu          sync.Mutex
	state       Snapshot
	active      *operation
	business    *T
	readConsent func() (settings.ConsentState, error)
	saveConsent func() error
	initialize  func(context.Context) (*T, error)
	invalidate  func()
}

func NewGate[T any](opts Options[T]) *Gate[T] {
	check := func() error {
		if opts.CheckSettingsPath != nil {
			return opts.CheckSettingsPath(opts.SettingsPath)
		}
		return nil
	}
	return &Gate[T]{
		state: Snapshot{Phase: Checking},
		readConsent: func() (settings.ConsentState, error) {
			if err := check(); err != nil {
				return settings.ConsentUnreadable, err
			}
			snapshot, err := settings.PeekConsent(opts.SettingsPath)
			return snapshot.State, err
		},
		saveConsent: func() error {
			if err := check(); err != nil {
				return err
			}
			if err := settings.AcceptPrivacyPolicy(opts.SettingsPath); err != nil {
				return err
			}
			return acceptance.ConsentSaved(opts.SettingsPath)
		},
		initialize: opts.Initialize,
		invalidate: opts.Invalidate,
	}
}

func (g *Gate[T]) Snapshot() Snapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state
}

func (g *Gate[T]) RequireBusiness() (*T, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state.Phase != Ready || g.business == nil {
		return nil, ErrBusinessUnavailable
	}
	return g.business, nil
}

func (g *Gate[T]) Bootstrap(ctx context.Context) (Snapshot, error) {
	return g.run(ctx, false, false)
}

// RetryBootstrap can supersede a stuck read-only check, not an in-progress
// consent transaction or initializer. Late results from that read are ignored.
func (g *Gate[T]) RetryBootstrap(ctx context.Context) (Snapshot, error) {
	return g.run(ctx, false, true)
}

// Accept should only be called on a user's explicit consent to both documents.
func (g *Gate[T]) Accept(ctx context.Context) (Snapshot, error) {
	return g.run(ctx, true, false)
}

func (g *Gate[T]) BeginExit() {
	g.mu.Lock()
	g.state.Phase, g.state.Err = Exiting, nil
	g.business = nil
	g.mu.Unlock()
	g.changed()
}

func (g *Gate[T]) run(ctx context.Context, accept, retry bool) (Snapshot, error) {
	g.mu.Lock()
	state := g.state
	switch {
	case state.Phase == Exiting:
		g.mu.Unlock()
		return state, ErrExiting
	case state.Phase == Ready:
		g.mu.Unlock()
		return state, nil
	case ctx.Err() != nil:
		g.mu.Unlock()
		return state, ctx.Err()
	}
	current := g.active
	if current != nil && !(state.Phase == Checking && (retry || accept)) {
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return g.Snapshot(), ctx.Err()
		case <-current.done:
			// Explicit consent still needs saving if it waited for a check,
			// e.g. a previously granted check failed during its initializer.
			if accept && !current.accept && current.state.Phase == NeedsConsent {
				return g.run(ctx, true, false)
			}
			return current.state, current.err
		}
	}
	op := &operation{done: make(chan struct{}), accept: accept}
	g.active = op
	g.state.Generation++
	g.state.Err = nil
	if accept {
		g.state.Phase = SavingConsent
	} else {
		g.state.Phase = Checking
		g.state.CheckingSince = time.Now()
	}
	g.mu.Unlock()
	g.changed()

	consent := settings.ConsentGranted
	if accept {
		if err := g.saveConsent(); err != nil {
			return g.finish(op, BlockedError, settings.ConsentUnreadable, nil, fmt.Errorf("save paired consent: %w", err))
		}
	} else {
		var err error
		consent, err = g.readConsent()
		if err != nil {
			return g.finish(op, BlockedError, settings.ConsentUnreadable, nil, fmt.Errorf("read consent: %w", err))
		}
		if consent != settings.ConsentGranted {
			return g.finish(op, NeedsConsent, consent, nil, nil)
		}
	}
	g.mu.Lock()
	if g.active != op || g.state.Phase == Exiting {
		g.mu.Unlock()
		return g.finish(op, Exiting, consent, nil, nil)
	}
	g.state.Phase, g.state.Consent = Starting, consent
	g.mu.Unlock()
	g.changed()

	var business *T
	var err error
	if g.initialize != nil {
		business, err = g.initialize(ctx)
	}
	if errors.Is(err, settings.ErrConsentChanged) {
		return g.finish(op, NeedsConsent, settings.ConsentNotGranted, nil, nil)
	}
	if err == nil && business == nil {
		err = errors.New("no business runtime constructed")
	}
	if err != nil {
		return g.finish(op, BlockedError, consent, nil, fmt.Errorf("initialize business: %w", err))
	}
	return g.finish(op, Ready, consent, business, nil)
}

func (g *Gate[T]) finish(op *operation, phase Phase, consent settings.ConsentState, b *T, err error) (Snapshot, error) {
	g.mu.Lock()
	changed := false
	switch {
	case g.state.Phase == Exiting:
		err = ErrExiting
		if g.active == op {
			g.active = nil
		}
	case g.active != op:
		err = errReplaced
	default:
		g.active, g.business = nil, b
		g.state.Phase, g.state.Consent, g.state.Err = phase, consent, err
		changed = true
	}
	op.state, op.err = g.state, err
	close(op.done)
	g.mu.Unlock()
	if changed {
		g.changed()
	}
	return op.state, err
}

func (g *Gate[T]) changed() {
	if g.invalidate != nil {
		g.invalidate()
	}
}
