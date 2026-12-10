package acceptance

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// CheckOutputDirectory validates an output or fixture location before the
// driver creates it. Unlike app-root preflight it inspects only the path
// components, not unrelated entries in an existing output parent.
func CheckOutputDirectory(path string) (string, error) {
	path, err := cleanPath(path)
	if err != nil {
		return "", err
	}
	identity, err := volumeIdentity(path)
	if err != nil {
		return "", err
	}
	locations, err := loadProtectedLocations()
	if err != nil {
		return "", err
	}
	if denied(identity, locations) {
		return "", fmt.Errorf("output overlaps a protected directory: %s", path)
	}
	var parents []string
	for p := path; p != filepath.Dir(p); p = filepath.Dir(p) {
		parents = append(parents, p)
	}
	for i := len(parents) - 1; i >= 0; i-- {
		parent := parents[i]
		info, err := os.Lstat(parent)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 || reparsePoint(info) {
			return "", fmt.Errorf("not an ordinary output directory: %s", parent)
		}
	}
	return path, nil
}

// RealDataDirectory identifies the OS profile's business storage, even when
// USERPROFILE is a synthetic profile supplied to a child process.
func RealDataDirectory() (string, error) {
	p, err := authoritativeHome()
	if err != nil {
		return "", err
	}
	p, err = cleanPath(p)
	if err != nil {
		return "", err
	}
	return filepath.Join(p, ".tokenscope"), nil
}
