package privacy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestConsentChecksPathBeforeReadAndBeforeWrite(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "settings.toml")
	refused := errors.New("synthetic redirected candidate")
	guards := 0
	g := NewGate(Options[struct{}]{SettingsPath: path, CheckSettingsPath: func(candidate string) error {
		guards++
		if candidate != path {
			t.Fatalf("unexpected candidate: %s", candidate)
		}
		return refused
	}, Initialize: func(context.Context) (*struct{}, error) {
		t.Fatal("guarded settings reached business initialization")
		return nil, nil
	}})
	if snap, err := g.Bootstrap(t.Context()); snap.Phase != BlockedError || !errors.Is(err, refused) {
		t.Fatalf("unguarded read: %+v %v", snap, err)
	}
	if snap, err := g.Accept(t.Context()); snap.Phase != BlockedError || !errors.Is(err, refused) {
		t.Fatalf("unguarded save: %+v %v", snap, err)
	}
	if guards != 2 {
		t.Fatalf("guard called %d times", guards)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("guarded accept modified settings: %v", err)
	}
}
