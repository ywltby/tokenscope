//go:build !windows

package settings

import "errors"

func openLegacyLevelDBSnapshot(string) (legacyLevelDBSnapshot, error) {
	return nil, errors.New("legacy WebView2 preferences are only supported on Windows")
}
