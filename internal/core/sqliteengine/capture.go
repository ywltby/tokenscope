package sqliteengine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"
)

const defaultLiveWALTimeout = 3 * time.Second

var (
	ErrSharingViolation = errors.New("SQLite snapshot source is in use")
	ErrHotJournal       = errors.New("SQLite snapshot has a nonempty rollback journal")
	ErrSnapshotTooLarge = errors.New("SQLite snapshot exceeds its byte limit")
	ErrInvalidSnapshot  = errors.New("invalid SQLite snapshot")
	ErrUnsafeSnapshot   = errors.New("SQLite snapshot source is not an independent ordinary path")
	ErrEmptySnapshot    = fmt.Errorf("%w: empty database and no WAL", ErrInvalidSnapshot)
	ErrInvalidWAL       = fmt.Errorf("%w: invalid WAL", ErrInvalidSnapshot)
)

// SnapshotLimitError reports only sizes and never includes source data.
type SnapshotLimitError struct {
	Actual, Limit uint64
}

func (e *SnapshotLimitError) Error() string {
	return fmt.Sprintf("%v: %d bytes (limit %d)", ErrSnapshotTooLarge, e.Actual, e.Limit)
}

func (e *SnapshotLimitError) Unwrap() error { return ErrSnapshotTooLarge }

// CaptureStats accounts for the main-file attempt and explicitly owned
// buffers. It excludes SQLite engine allocations and the OS cache.
type CaptureStats struct {
	Attempted, Opened    int
	BytesRead, PeakBytes int64
	// GuardDuration covers acquiring, reading and releasing protected files.
	// It excludes content hashing, WAL replay and subsequent SQLite queries.
	GuardDuration time.Duration
}

type FreezeOptions struct {
	// NativeParent is the authorized canonical profile. If provided, the
	// immediate conversations directory is held with read sharing only.
	// A busy native member is not classified via any second handle.
	NativeParent string
	Stats        *CaptureStats
	// ExactPath requires a canonical pathname for the main file so the
	// captured sidecars belong to that name, including on 8.3 volumes.
	ExactPath bool
	// AllowLiveWAL permits a strict read-only WAL fallback on Windows when
	// the writer holds the database open in active WAL mode with -shm.
	AllowLiveWAL bool
	// LiveWALTimeout bounds short retries when waiting for transient WAL
	// header updates or checkpoints. Zero uses defaultLiveWALTimeout (3s).
	LiveWALTimeout time.Duration
}

// FrozenSQLite owns one detached main/WAL capture. Open consumes its buffers.
type FrozenSQLite struct {
	key, digest string
	db, wal     []byte
	pin         *walPin
	sizeBytes   uint64
	limit       int64
	stats       *CaptureStats
	consumed    bool
}

// FreezeReadOnly copies just the source DB and optional WAL, with no SQLite
// connection or caller retry. No file handles remain held on return.
func FreezeReadOnly(path string, maxBytes int64, opts FreezeOptions) (*FrozenSQLite, error) {
	return FreezeReadOnlyContext(context.Background(), path, maxBytes, opts)
}

// FreezeReadOnlyContext is like FreezeReadOnly and honors ctx cancellation
// during live-WAL fallback retries when opts.AllowLiveWAL is enabled.
func FreezeReadOnlyContext(ctx context.Context, path string, maxBytes int64, opts FreezeOptions) (*FrozenSQLite, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxBytes <= 0 || maxBytes > int64(math.MaxInt) {
		return nil, fmt.Errorf("%w: invalid caller limit %d", ErrSnapshotTooLarge, maxBytes)
	}
	path, err := absoluteDBPath(path)
	if err != nil {
		return nil, err
	}
	var since time.Time
	if opts.Stats != nil {
		since = time.Now()
	}
	key, db, wal, pin, err := captureFrozen(ctx, path, uint64(maxBytes), opts)
	if opts.Stats != nil {
		opts.Stats.GuardDuration += time.Since(since)
	}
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
	return &FrozenSQLite{key: key, digest: hex.EncodeToString(h.Sum(nil)), db: db, wal: wal, pin: pin,
		sizeBytes: uint64(len(db)) + uint64(len(wal)), limit: maxBytes, stats: opts.Stats}, nil
}

func (f *FrozenSQLite) Key() string       { return f.key }
func (f *FrozenSQLite) Digest() string    { return f.digest }
func (f *FrozenSQLite) SizeBytes() uint64 { return f.sizeBytes }

// Open replays committed WAL frames and creates a restricted readervfs
// connection to an immutable image, without exposing an original pathname.
func (f *FrozenSQLite) Open() (*Snapshot, error) {
	if f.consumed {
		return nil, errors.New("frozen SQLite image has already been opened")
	}
	f.consumed = true
	db, wal, pin := f.db, f.wal, f.pin
	f.db, f.wal, f.pin = nil, nil, nil
	image, err := replaySnapshotWALPinned(db, wal, f.limit, pin)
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
