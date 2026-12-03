package sqliteengine

import (
	"errors"
	"fmt"
	"math"
)

var (
	ErrSharingViolation = errors.New("SQLite snapshot source is in use")
	ErrHotJournal       = errors.New("SQLite snapshot has a nonempty rollback journal")
	ErrSnapshotTooLarge = errors.New("SQLite snapshot exceeds its byte limit")
	ErrInvalidSnapshot  = errors.New("invalid SQLite snapshot")
	ErrUnsafeSnapshot   = errors.New("SQLite snapshot source is not an independent ordinary path")
	ErrEmptySnapshot    = fmt.Errorf("%w: empty database and no WAL", ErrInvalidSnapshot)
)

// CaptureReadOnly freezes a main database and optional WAL, replays the
// committed content in memory, and opens it through the restricted snapshot
// connection. The caller supplies a limit on both captured bytes (main+WAL)
// and reconstructed image bytes, and owns any retry policy. No source path is
// passed to SQLite, nor are source rollback or shared-memory files created.
func CaptureReadOnly(path string, maxBytes int64) (*Snapshot, error) {
	if maxBytes <= 0 || maxBytes > int64(math.MaxInt) {
		return nil, fmt.Errorf("%w: invalid caller limit %d", ErrSnapshotTooLarge, maxBytes)
	}
	path, err := absoluteDBPath(path)
	if err != nil {
		return nil, err
	}
	db, wal, err := captureFrozen(path, uint64(maxBytes))
	if err != nil {
		return nil, err
	}
	if len(db) == 0 && len(wal) == 0 {
		return nil, ErrEmptySnapshot
	}
	image, err := replaySnapshotWAL(db, wal, maxBytes)
	if err != nil {
		return nil, err
	}
	return OpenSnapshotReadOnly(image)
}
