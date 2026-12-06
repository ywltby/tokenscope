//go:build !acceptance

package acceptance

import (
	"fmt"
	"path/filepath"
)

// DefaultCCSSourcePath derives the ordinary manual import path without
// reading any file or creating the CCS directory.
func DefaultCCSSourcePath() (string, error) {
	home, err := authoritativeHome()
	if err != nil {
		return "", fmt.Errorf("无法定位用户主目录: %w", err)
	}
	return filepath.Join(home, ".cc-switch", "cc-switch.db"), nil
}
