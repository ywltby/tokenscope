package qoder

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"strings"
)

// NormalizeProjectRoot mirrors the worker runtime's project-root projection:
// resolve against the working directory, use forward slashes, and fold case on
// Windows and macOS.
func NormalizeProjectRoot(projectRoot string) (string, error) {
	if strings.TrimSpace(projectRoot) == "" {
		return "", ErrProjectRootUnavailable
	}
	absolute, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", err
	}
	normalized := strings.ReplaceAll(absolute, `\`, "/")
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		normalized = strings.ToLower(normalized)
	}
	return normalized, nil
}

// ProjectHash returns the SHA-256 hex digest bound into the segment AAD.
func ProjectHash(projectRoot string) (string, error) {
	normalized, err := NormalizeProjectRoot(projectRoot)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:]), nil
}
