//go:build acceptance

package main

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

// Freeze the trace configuration only after the root/endpoint check.
func configureAcceptance(cfg *acceptance.Config) error {
	if err := acceptance.BootstrapTrace(*cfg); err != nil {
		return err
	}
	return isolateFrameworkEnvironment(cfg)
}

// MyGo's D3D11 shader cache reads os.UserCacheDir directly, not App.Path.
// Keep pre-consent renderer artifacts out of both the host profile and
// TokenScope's gated data directory. Legacy WebView preferences still use
// the checked <root>/webview path independently of these environment values.
func isolateFrameworkEnvironment(cfg *acceptance.Config) error {
	cache, err := cfg.CheckedPath(filepath.Join(cfg.Root, "framework"))
	if err != nil {
		return err
	}
	root, err := cfg.CheckedPath(cfg.Root)
	if err != nil {
		return err
	}
	var paths [][2]string
	if runtime.GOOS == "windows" {
		paths = [][2]string{{"LOCALAPPDATA", cache}, {"APPDATA", cache}, {"TMP", root}, {"TEMP", root}}
	} else {
		paths = [][2]string{{"XDG_CACHE_HOME", cache}, {"XDG_CONFIG_HOME", cache}, {"TMPDIR", root}}
	}
	for _, pair := range paths {
		if err := os.Setenv(pair[0], pair[1]); err != nil {
			return err
		}
	}
	return nil
}
