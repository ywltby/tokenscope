//go:build !windows

package sqliteengine

import (
	"context"
	"fmt"
	"io"
	"os"
)

func captureFrozen(_ context.Context, path string, _ uint64, _ FreezeOptions) (key string, db, wal []byte, pin *walPin, err error) {
	// Do not claim a frozen capture on systems without the same
	// mandatory write/delete exclusion. An absent legacy input is distinct.
	if _, err := os.Lstat(path); err != nil {
		return "", nil, nil, nil, err
	}
	return "", nil, nil, nil, fmt.Errorf("%w: no mandatory read/delete sharing guard on this platform", ErrUnsafeSnapshot)
}

func frozenUserVersion(path string) (int64, error) {
	_, _, _, _, err := captureFrozen(context.Background(), path, 0, FreezeOptions{})
	return 0, err
}

func withProtectedPages(ctx context.Context, path string, opts FreezeOptions, _ func(ProtectedSnapshotInfo, io.ReaderAt, io.ReaderAt, int64, int64, *walPin) error) error {
	_, _, _, _, err := captureFrozen(ctx, path, 0, opts)
	return err
}
