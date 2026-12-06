//go:build acceptance && windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestAcceptanceFrameworkEnvironmentDoesNotUseHostProfile(t *testing.T) {
	fixture := testutil.RecycledTempDir(t)
	root, host := filepath.Join(fixture, "isolated"), filepath.Join(fixture, "host")
	for _, dir := range []string{root, host} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, variable := range []string{"LOCALAPPDATA", "APPDATA", "TEMP", "TMP"} {
		t.Setenv(variable, host)
	}
	cfg, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	if err := isolateFrameworkEnvironment(&cfg); err != nil {
		t.Fatal(err)
	}
	for _, variable := range []string{"LOCALAPPDATA", "APPDATA", "TEMP", "TMP"} {
		got := os.Getenv(variable)
		if got == host || got == "" {
			t.Fatalf("%s still points to the synthetic host: %q", variable, got)
		}
		if _, err := cfg.CheckedPath(got); err != nil {
			t.Fatalf("%s escaped isolation: %v", variable, err)
		}
	}
	for _, dir := range []string{root, host} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("staging process paths wrote %s: %v %v", dir, entries, err)
		}
	}
}
