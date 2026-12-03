package sqliteengine

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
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
	ErrInvalidWAL       = fmt.Errorf("%w: invalid WAL", ErrInvalidSnapshot)
)

// CaptureStats accounts for the main-file attempt and explicitly owned
// buffers. It excludes SQLite engine allocations and the OS cache.
type CaptureStats struct {
	Attempted, Opened    int
	BytesRead, PeakBytes int64
}

type FreezeOptions struct {
	// NativeParent is the authorized canonical profile. If provided, the
	// immediate conversations directory is held with read sharing only.
	// A busy native member is not classified via any second handle.
	NativeParent string
	Stats        *CaptureStats
}

// FrozenSQLite owns one detached main/WAL capture. Open consumes its buffers.
type FrozenSQLite struct {
	key, digest string
	db, wal     []byte
	limit       int64
	stats       *CaptureStats
	consumed    bool
}

// FreezeReadOnly copies just the source DB and optional WAL, with no SQLite
// connection or caller retry. No file handles remain held on return.
func FreezeReadOnly(path string, maxBytes int64, opts FreezeOptions) (*FrozenSQLite, error) {
	if maxBytes <= 0 || maxBytes > int64(math.MaxInt) {
		return nil, fmt.Errorf("%w: invalid caller limit %d", ErrSnapshotTooLarge, maxBytes)
	}
	path, err := absoluteDBPath(path)
	if err != nil {
		return nil, err
	}
	key, db, wal, err := captureFrozen(path, uint64(maxBytes), opts)
	if err != nil {
		return nil, err
	}
	if len(db) == 0 && len(wal) == 0 {
		return nil, ErrEmptySnapshot
	}
	h := sha256.New()
	for _, part := range [][]byte{db, wal} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		_, _ = h.Write(n[:])
		_, _ = h.Write(part)
	}
	return &FrozenSQLite{key: key, digest: hex.EncodeToString(h.Sum(nil)), db: db, wal: wal, limit: maxBytes, stats: opts.Stats}, nil
}

func (f *FrozenSQLite) Key() string    { return f.key }
func (f *FrozenSQLite) Digest() string { return f.digest }

// Open replays committed WAL frames and creates a restricted readervfs
// connection to an immutable image, without exposing an original pathname.
func (f *FrozenSQLite) Open() (*Snapshot, error) {
	if f.consumed {
		return nil, errors.New("frozen SQLite image has already been opened")
	}
	f.consumed = true
	db, wal := f.db, f.wal
	f.db, f.wal = nil, nil
	image, err := replaySnapshotWAL(db, wal, f.limit)
	if err != nil {
		return nil, err
	}
	var grown int
	if cap(image) > cap(db) {
		grown = cap(db)
	}
	if f.stats != nil {
		f.stats.PeakBytes = max(f.stats.PeakBytes, int64(cap(image))+int64(cap(wal))+int64(grown),
			int64(cap(image))+int64(len(image)))
	}
	return OpenSnapshotReadOnly(image)
}

// CaptureReadOnly freezes, replays and opens a restricted snapshot. The
// caller supplies both the captured/expanded byte cap and any retry policy.
func CaptureReadOnly(path string, maxBytes int64) (*Snapshot, error) {
	f, err := FreezeReadOnly(path, maxBytes, FreezeOptions{})
	if err != nil {
		return nil, err
	}
	return f.Open()
}
