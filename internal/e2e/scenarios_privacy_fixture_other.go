//go:build !windows

package e2e

import (
	"errors"
	"io/fs"
)

func privacyRegistrySnapshot() (string, error) {
	return "", errors.New("privacy registry assertions require Windows")
}

func privacyMakeJunction(_ *Case, _, _ string) error {
	return errors.New("legacy WebView2 junction fixture requires Windows")
}

func privacyIsReparse(info fs.FileInfo) bool {
	return info.Mode()&fs.ModeSymlink != 0
}
