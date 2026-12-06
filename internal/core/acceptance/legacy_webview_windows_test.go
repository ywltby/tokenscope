//go:build windows

package acceptance

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestLegacyWebViewDirRequiresGenuineConfig(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	cfg, err := ValidateAcceptanceEnv(root, "", BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(cfg.Root, "webview")
	got, err := LegacyWebViewDir(cfg)
	if err != nil || got != want {
		t.Fatalf("LegacyWebViewDir = %q, %v; want %q", got, err, want)
	}
	if _, err := os.Lstat(want); !os.IsNotExist(err) {
		t.Fatalf("path derivation created a directory or inspected a wrong path: %v", err)
	}
	changed := cfg
	changed.Root = filepath.Join(cfg.Root, "another-root")
	if err := os.Mkdir(changed.Root, 0700); err != nil {
		t.Fatal(err)
	}
	movedEndpoint := cfg
	movedEndpoint.Endpoint = filepath.Join(cfg.Root, "invented.sock")
	for _, invalid := range []Config{{}, {Root: cfg.Root}, changed, movedEndpoint} {
		if path, err := LegacyWebViewDir(invalid); err == nil {
			t.Errorf("unvalidated configuration yielded %q", path)
		}
	}
}

func TestLegacyWebViewDirRejectsLinksAddedAfterValidation(t *testing.T) {
	for _, kind := range []string{"symlink-ancestor", "junction-ancestor", "hard-linked-file"} {
		t.Run(kind, func(t *testing.T) {
			fixture := testutil.RecycledTempDir(t)
			root, peer := filepath.Join(fixture, "root"), filepath.Join(fixture, "outside")
			for _, dir := range []string{root, peer} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := ValidateAcceptanceEnv(root, "", BeforeSpawn)
			if err != nil {
				t.Fatal(err)
			}
			webview := filepath.Join(root, "webview")
			if err := os.Mkdir(webview, 0700); err != nil {
				t.Fatal(err)
			}
			witness := filepath.Join(peer, "CURRENT")
			if err := os.WriteFile(witness, []byte("untouched"), 0600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink-ancestor":
				err = os.Symlink(peer, filepath.Join(webview, "EBWebView"))
			case "junction-ancestor":
				cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `
$ErrorActionPreference = 'Stop'
New-Item -ItemType Junction -Path $env:TOKENSCOPE_TEST_JUNCTION -Target $env:TOKENSCOPE_TEST_PEER | Out-Null
`)
				cmd.Env = append(os.Environ(), "TOKENSCOPE_TEST_JUNCTION="+filepath.Join(webview, "EBWebView"), "TOKENSCOPE_TEST_PEER="+peer)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("create synthetic junction: %v\n%s", err, output)
				}
			case "hard-linked-file":
				err = os.Link(witness, filepath.Join(webview, "CURRENT"))
			}
			if err != nil {
				t.Fatal(err)
			}
			if path, err := LegacyWebViewDir(cfg); err == nil {
				t.Errorf("accepted changed linked path %q", path)
			}
			if got, err := os.ReadFile(witness); err != nil || string(got) != "untouched" {
				t.Errorf("outside witness changed: %q, %v", got, err)
			}
		})
	}
}
