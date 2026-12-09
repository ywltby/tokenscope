package acceptance

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type validatedPaths struct {
	root, endpoint string
}

func (cfg Config) checkedRoot() (string, error) {
	if cfg.validated.root == "" || cfg.Root != cfg.validated.root || cfg.Endpoint != cfg.validated.endpoint {
		return "", errors.New("acceptance configuration was not validated or was changed")
	}
	// Reject new aliases and redirected ancestors before inspecting a
	// descendant. Configuration is a preflight proof, not a directory lock.
	identity, err := volumeIdentity(cfg.Root)
	if err != nil {
		return "", err
	}
	locations, err := loadProtectedLocations()
	if err != nil {
		return "", err
	}
	if denied(identity, locations) {
		return "", errors.New("acceptance root overlaps a protected path")
	}
	resolved, err := realDirectory(cfg.Root)
	if err != nil {
		return "", err
	}
	if resolved != cfg.Root {
		return "", errors.New("validated acceptance root changed its canonical path")
	}
	return cfg.Root, nil
}

// LegacyWebViewDir derives the old preference root, not permission to open
// files. The migration reader rechecks and holds the directories it opens.
func LegacyWebViewDir(cfg Config) (string, error) {
	root, err := cfg.checkedRoot()
	if err != nil {
		return "", err
	}
	path := filepath.Join(root, "webview")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() || reparsePoint(info) {
		return "", fmt.Errorf("legacy WebView root is not an ordinary directory: %s", path)
	}
	if err := scanRoot(path, "", BeforeSpawn); err != nil {
		return "", fmt.Errorf("inspect legacy WebView root: %w", err)
	}
	return path, nil
}

// checkedDescendant inspects one path component at a time without
// following links. Missing suffixes are preserved for before-open traces.
func (cfg Config) checkedDescendant(path string) (string, error) {
	root, err := cfg.checkedRoot()
	if err != nil {
		return "", err
	}
	path, err = cleanPath(path)
	if err != nil {
		return "", err
	}
	if !contains(root, path, runtime.GOOS == "windows") {
		return "", fmt.Errorf("path is outside the acceptance root: %s", path)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path is outside the acceptance root: %s", path)
	}
	if rel == "." {
		return root, nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	current := root
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			return filepath.Join(root, rel), nil
		}
		if err != nil {
			return "", err
		}
		if reparsePoint(info) {
			return "", fmt.Errorf("reparse point in acceptance path: %s", current)
		}
		if info.IsDir() {
			continue
		}
		if i < len(parts)-1 || !info.Mode().IsRegular() {
			return "", fmt.Errorf("not an ordinary acceptance path: %s", current)
		}
		if err := requireSingleLink(current, info); err != nil {
			return "", err
		}
	}
	return current, nil
}

// CheckedPath rechecks the validated root and one descendant immediately
// before acceptance-only file I/O. It does not open the descendant.
func (cfg Config) CheckedPath(path string) (string, error) {
	return cfg.checkedDescendant(path)
}
