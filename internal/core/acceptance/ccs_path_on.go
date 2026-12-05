//go:build acceptance

package acceptance

import (
	"errors"
	"path/filepath"
)

// DefaultCCSSourcePath is metadata only. An acceptance build cannot derive
// a host CCS location even if its environment already contains a root string.
func DefaultCCSSourcePath() (string, error) {
	trace := activeTrace.Load()
	if trace == nil {
		return "", errors.New("验收 CCS 默认路径要求先 bootstrap 合法隔离根")
	}
	root, err := trace.paths.checkedRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "sources", "cc-switch", "cc-switch.db"), nil
}
