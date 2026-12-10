//go:build !windows

package sqliteengine

import (
	"fmt"
	"io"
	"os"
)

func captureFrozen(path string, _ uint64, _ FreezeOptions) (key string, db, wal []byte, err error) {
	// Do not claim a frozen capture on systems without the same
	// mandatory write/delete exclusion. An absent legacy input is distinct.
	if _, err := os.Lstat(path); err != nil {
		return "", nil, nil, err
	}
	return "", nil, nil, fmt.Errorf("%w: no mandatory read/delete sharing guard on this platform", ErrUnsafeSnapshot)
}

func frozenUserVersion(path string) (int64, error) {
	_, _, _, err := captureFrozen(path, 0, FreezeOptions{})
	return 0, err
}

func withProtectedPages(path string, opts FreezeOptions, _ func(ProtectedSnapshotInfo, io.ReaderAt, io.ReaderAt, int64, int64) error) error {
	_, _, _, err := captureFrozen(path, 0, opts)
	return err
}
