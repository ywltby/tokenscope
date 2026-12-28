package privacy_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func pairedConsent(policy, agreement int) string {
	return fmt.Sprintf("privacy_policy_accepted = true\nprivacy_policy_revision = %d\nuser_agreement_accepted = true\nuser_agreement_revision = %d\n", policy, agreement)
}

func TestConsentRevokedBetweenPreflightAndInitialization(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	if err := settings.AcceptPrivacyPolicy(path); err != nil {
		t.Fatal(err)
	}
	gate := privacy.NewGate(privacy.Options[int]{SettingsPath: path, Initialize: func(context.Context) (*int, error) {
		if err := os.WriteFile(path, []byte("privacy_policy_accepted = false\n"), 0600); err != nil {
			return nil, err
		}
		_, err := settings.LoadConsented(path)
		return nil, err
	}})
	if state, err := gate.Bootstrap(t.Context()); err != nil || state.Phase != privacy.NeedsConsent {
		t.Fatalf("after revocation = %+v, %v", state, err)
	}
	if b, err := gate.RequireBusiness(); b != nil || !errors.Is(err, privacy.ErrBusinessUnavailable) {
		t.Fatalf("business after revocation = %v, %v", b, err)
	}
}

func TestUnacceptedGateDoesNotInitializeOrChangeFiles(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "settings.toml")
	if err := os.WriteFile(filepath.Join(root, "settings.json"), []byte(`{"privacy_policy_accepted":true,"privacy_policy_revision":8,"user_agreement_accepted":true,"user_agreement_revision":8}`), 0600); err != nil {
		t.Fatal(err)
	}
	newGate := func(t *testing.T) *privacy.Gate[int] {
		t.Helper()
		return privacy.NewGate(privacy.Options[int]{SettingsPath: path, Initialize: func(context.Context) (*int, error) {
			t.Error("pre-consent business initializer reached")
			return nil, errors.New("unreachable")
		}})
	}
	assertDenied := func(t *testing.T, gate *privacy.Gate[int]) {
		t.Helper()
		if b, err := gate.RequireBusiness(); b != nil || !errors.Is(err, privacy.ErrBusinessUnavailable) {
			t.Fatalf("RequireBusiness = %v, %v", b, err)
		}
	}
	gate := newGate(t)
	assertDenied(t, gate)
	if state, err := gate.Bootstrap(t.Context()); err != nil || state.Phase != privacy.NeedsConsent || state.Consent != settings.ConsentMissing {
		t.Fatalf("legacy JSON must not authorize: %+v, %v", state, err)
	}
	assertDenied(t, gate)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bootstrap created %s: %v", path, err)
	}

	for _, revs := range [][2]int{{1, 1}, {2, 2}, {3, 3}, {4, 4}, {5, 5}, {6, 6}, {7, 7}, {7, 8}, {8, 7}, {8, 8}, {8, 9}, {9, 8}, {9, 9}, {9, 10}, {10, 9}, {10, 10}, {10, 11}, {11, 10}, {11, 11}, {11, 12}, {12, 11}, {12, 12}, {12, 13}, {13, 12}, {13, 13}, {13, 14}, {14, 13}, {15, 15}} {
		t.Run(fmt.Sprint(revs), func(t *testing.T) {
			body := pairedConsent(revs[0], revs[1])
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			gate := newGate(t)
			if state, err := gate.Bootstrap(t.Context()); err != nil || state.Phase != privacy.NeedsConsent || state.Consent != settings.ConsentStaleRevision {
				t.Fatalf("bootstrap = %+v, %v", state, err)
			}
			// Having confirmed consent is NOT a live disk read. RequireBusiness
			// stays denied until this gate explicitly checks or accepts.
			assertDenied(t, gate)
			got, err := os.ReadFile(path)
			after, statErr := os.Stat(path)
			if err != nil || statErr != nil || string(got) != body || !after.ModTime().Equal(before.ModTime()) {
				t.Fatalf("settings changed: %s, %v, %v", got, err, statErr)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 2 || entries[0].Name() != "settings.json" || entries[1].Name() != "settings.toml" {
				t.Fatalf("pre-consent directory changed: %v, %v", entries, err)
			}
		})
	}
}

func TestCorruptConsentIsBlockedWithoutRewrite(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	body := "privacy_policy_accepted = true\n[bad\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	gate := privacy.NewGate(privacy.Options[int]{SettingsPath: path, Initialize: func(context.Context) (*int, error) {
		t.Error("initializer reached with corrupt settings")
		return nil, errors.New("unreachable")
	}})
	if state, err := gate.Bootstrap(t.Context()); err == nil || state.Phase != privacy.BlockedError {
		t.Fatalf("bootstrap = %+v, %v", state, err)
	}
	if state, err := gate.Accept(t.Context()); err == nil || state.Phase != privacy.BlockedError {
		t.Fatalf("accept = %+v, %v", state, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != body {
		t.Fatalf("corrupt settings changed: %q, %v", got, err)
	}
}

func TestConcurrentAcceptPersistsPairedConsentBeforeSingleInitialization(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	if err := os.WriteFile(path, []byte(pairedConsent(6, 6)), 0600); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	value := 123
	gate := privacy.NewGate(privacy.Options[int]{SettingsPath: path, Initialize: func(ctx context.Context) (*int, error) {
		if state, err := settings.ReadConsent(path); err != nil || state != settings.ConsentGranted {
			t.Errorf("initialize before paired consent reached disk: %v, %v", state, err)
		}
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
			return &value, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if state, err := gate.Accept(t.Context()); err != nil || state.Phase != privacy.Ready {
				t.Errorf("Accept = %+v, %v", state, err)
			}
		})
	}
	<-entered
	if b, err := gate.RequireBusiness(); b != nil || !errors.Is(err, privacy.ErrBusinessUnavailable) || gate.Snapshot().Phase != privacy.Starting {
		t.Errorf("handle exposed during initialization: %v, %v, %+v", b, err, gate.Snapshot())
	}
	close(release)
	wg.Wait()
	if state, err := gate.Bootstrap(t.Context()); err != nil || state.Phase != privacy.Ready || calls.Load() != 1 {
		t.Fatalf("bootstrap = %+v, %v, initializer calls=%d", state, err, calls.Load())
	}
	if b, err := gate.RequireBusiness(); b != &value || err != nil {
		t.Fatalf("ready business = %v, %v", b, err)
	}
}

func TestBootstrapOfCurrentConsentDoesNotRewriteSettings(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	rev := int(settings.PrivacyPolicyRevision)
	body := "# preserve this exact source\n" + pairedConsent(rev, rev)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	gate := privacy.NewGate(privacy.Options[int]{SettingsPath: path, Initialize: func(context.Context) (*int, error) {
		value := 1
		return &value, nil
	}})
	if state, err := gate.Bootstrap(t.Context()); err != nil || state.Phase != privacy.Ready {
		t.Fatalf("bootstrap = %+v, %v", state, err)
	}
	gate.BeginExit()
	if b, err := gate.RequireBusiness(); b != nil || !errors.Is(err, privacy.ErrBusinessUnavailable) {
		t.Fatalf("exiting business = %v, %v", b, err)
	}
	if state, err := gate.Accept(t.Context()); !errors.Is(err, privacy.ErrExiting) || state.Phase != privacy.Exiting {
		t.Fatalf("Accept after exit = %+v, %v", state, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != body {
		t.Fatalf("settings changed: %q, %v", got, err)
	}
}
