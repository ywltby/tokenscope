//go:build acceptance && windows

package autostart

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func shimFixture(t *testing.T) (*Manager, acceptance.Config, string) {
	t.Helper()
	root := testutil.RecycledTempDir(t)
	cfg, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := New("", &cfg)
	if err != nil {
		t.Fatal(err)
	}
	return manager, cfg, filepath.Join(root, "autostart-state.json")
}

func TestAcceptanceShimReadsAndWritesInsideValidatedRoot(t *testing.T) {
	manager, cfg, path := shimFixture(t)
	if err := manager.Migrate(); err != nil {
		t.Fatal(err)
	}
	if got, err := manager.Status(); got || err != nil {
		t.Fatalf("missing shim = %v, %v; want false, nil", got, err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading missing shim created state or gave unexpected error: %v", err)
	}

	for _, enabled := range []bool{true, false} {
		if err := manager.Set(enabled); err != nil {
			t.Fatal(err)
		}
		got, err := New("", &cfg)
		if err != nil {
			t.Fatal(err)
		}
		if enabledOnRestart, err := got.Status(); enabledOnRestart != enabled || err != nil {
			t.Fatalf("persisted status = %v, %v; want %v, nil", enabledOnRestart, err, enabled)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var saved map[string]bool
		if err := json.Unmarshal(body, &saved); err != nil || len(saved) != 1 || saved["enabled"] != enabled {
			t.Fatalf("incompatible shim JSON: %s, %v", body, err)
		}
		if _, ok := saved["enabled"]; !ok {
			t.Fatalf("shim JSON did not record disabled as a boolean: %s", body)
		}
	}
}

func TestAcceptanceShimRejectsUnvalidatedRoot(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for _, cfg := range []*acceptance.Config{nil, {}, {Root: root}} {
		if _, err := New("", cfg); err == nil {
			t.Fatalf("unvalidated root was accepted: %+v", cfg)
		}
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Fatalf("invalid root changed the fixture: %v, %v", files, err)
	}
}

func TestAcceptanceShimRejectsCorruptState(t *testing.T) {
	manager, _, path := shimFixture(t)
	for _, raw := range []string{`not json`, `{}`, `{"enabled":null}`, `{"enabled":"true"}`} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Status(); err == nil {
			t.Fatalf("malformed state accepted: %q", raw)
		}
	}
}

func TestAcceptanceShimRejectsHardlinkedStateAfterConstruction(t *testing.T) {
	manager, cfg, path := shimFixture(t)
	target := filepath.Join(cfg.Root, "witness.json")
	original := []byte(`{"enabled":true}`)
	if err := os.WriteFile(target, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Status(); err == nil {
		t.Fatal("read accepted a hardlinked state")
	}
	if err := manager.Set(false); err == nil {
		t.Fatal("write accepted a hardlinked state")
	}
	for _, checked := range []string{target, path} {
		if got, err := os.ReadFile(checked); !bytes.Equal(got, original) || err != nil {
			t.Fatalf("rejected write modified fixture %s: %q; %v", checked, got, err)
		}
	}
}
