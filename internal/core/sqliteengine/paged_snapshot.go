package sqliteengine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/ncruces/go-sqlite3"
)

// ProtectedSnapshotInfo identifies the guarded source and its physical size.
// The size is informational, not a bound on opening the database.
type ProtectedSnapshotInfo struct {
	// FileIdentity belongs to the already protected main file, independent of WAL rotation. Empty if unavailable.
	FileIdentity string
	Key          string
	SizeBytes    uint64
}

// WithProtectedSnapshot exposes an immutable page view during visit. It owns
// the SQLite connection and all source handles. Visit must not retain the
// snapshot. No SQLite connection is ever opened to the source pathname.
func WithProtectedSnapshot(ctx context.Context, path string, opts FreezeOptions, visit func(*Snapshot, ProtectedSnapshotInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := absoluteDBPath(path)
	if err != nil {
		return err
	}
	if opts.Stats != nil {
		start := time.Now()
		defer func() { opts.Stats.GuardDuration += time.Since(start) }()
	}
	return withProtectedPages(ctx, path, opts, func(info ProtectedSnapshotInfo, main, wal io.ReaderAt, mainSize, walSize int64, pin *walPin) (err error) {
		view, err := newPageViewWithPin(ctx, main, mainSize, wal, walSize, pin, opts.Stats)
		if err != nil {
			return err
		}
		snapshot, err := openSnapshotReader(view, view.size, sqlite3.OpenFlags, configureSnapshot)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, snapshot.Close(), ctx.Err()) }()
		snapshot.conn.SetInterrupt(ctx)
		return visit(snapshot, info)
	})
}

type snapshotReadAt struct {
	io.ReaderAt
	stats *CaptureStats
}

func (r snapshotReadAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	r.stats.BytesRead += int64(n)
	return n, err
}

// pageView retains offsets, not copies of data pages. Reads may span pages;
// each page comes from the last committed WAL frame or the locked main file.
type pageView struct {
	ctx                      context.Context
	main, wal                io.ReaderAt
	mainSize, pageSize, size int64
	frames                   map[uint32]int64
}

func newPageView(ctx context.Context, main io.ReaderAt, mainSize int64, wal io.ReaderAt, walSize int64, stats *CaptureStats) (*pageView, error) {
	return newPageViewWithPin(ctx, main, mainSize, wal, walSize, nil, stats)
}

func newPageViewWithPin(ctx context.Context, main io.ReaderAt, mainSize int64, wal io.ReaderAt, walSize int64, pin *walPin, stats *CaptureStats) (*pageView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if mainSize == 0 && walSize == 0 {
		return nil, ErrEmptySnapshot
	}
	if stats != nil {
		main = snapshotReadAt{main, stats}
		if wal != nil {
			wal = snapshotReadAt{wal, stats}
		}
	}
	var header [sqliteHeaderBytes]byte
	if mainSize < int64(len(header)) {
		return nil, fmt.Errorf("%w: truncated main database header", ErrInvalidSnapshot)
	}
	if _, err := main.ReadAt(header[:], 0); err != nil {
		return nil, fmt.Errorf("read protected SQLite main header: %w", err)
	}
	pageSize := int64(snapshotHeaderPageSize(header[:]))
	if pageSize == 0 || mainSize%pageSize != 0 || mainSize/pageSize > math.MaxUint32 {
		return nil, fmt.Errorf("%w: main database page format", ErrInvalidSnapshot)
	}
	view := &pageView{ctx: ctx, main: main, wal: wal, mainSize: mainSize, pageSize: pageSize, size: mainSize}
	if pin != nil {
		if pin.nPage > 0 {
			if int64(pin.nPage) > math.MaxInt64/pageSize {
				return nil, fmt.Errorf("%w: pinned page count overflow", ErrInvalidWAL)
			}
		}
		if pin.mxFrame == 0 {
			if pin.nPage > 0 {
				pinnedSize := int64(pin.nPage) * pageSize
				if pinnedSize > mainSize {
					return nil, errWALPinMismatch
				}
				view.size = pinnedSize
			}
			return view, nil
		}
		walLimit, ok := pin.walBytes(pageSize)
		if !ok || wal == nil || walSize < walLimit {
			return nil, errWALPinMismatch
		}
		if err := view.indexWALPinned(walLimit, pin, stats); err != nil {
			return nil, err
		}
	} else {
		if walSize < walHeaderBytes {
			return view, nil
		}
		if err := view.indexWAL(walSize, stats); err != nil {
			return nil, err
		}
	}
	if pos, ok := view.frames[1]; ok {
		if _, err := wal.ReadAt(header[:], pos); err != nil {
			return nil, fmt.Errorf("read protected SQLite WAL page one: %w", err)
		}
		if int64(snapshotHeaderPageSize(header[:])) != pageSize {
			return nil, fmt.Errorf("%w: committed WAL page one format", ErrInvalidWAL)
		}
	}
	return view, nil
}

const walPageReadBuffer = 256 << 10

// A buffered read can yield a complete parse unit and still fail to read
// bytes it attempted to prefetch. Keep that failure distinct from a broken
// checksum so it cannot be accepted as the end of a valid prefix.
type walReadAttempt struct {
	io.ReaderAt
	err error
}

func (r *walReadAttempt) ReadAt(p []byte, offset int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, offset)
	if err == io.EOF && n == len(p) {
		err = nil // ReaderAt is allowed to return EOF with a complete read.
	}
	if err == nil && n != len(p) {
		err = io.ErrUnexpectedEOF
	}
	if r.err == nil {
		r.err = err
	}
	return n, err
}

func (r *pageView) indexWAL(length int64, stats *CaptureStats) error {
	attempt := walReadAttempt{ReaderAt: r.wal}
	input := bufio.NewReaderSize(io.NewSectionReader(&attempt, 0, length), walPageReadBuffer)
	read := func(p []byte) error {
		_, err := io.ReadFull(input, p)
		if attempt.err != nil {
			return attempt.err
		}
		if err != nil {
			return err
		}
		return r.ctx.Err()
	}
	var header [walHeaderBytes]byte
	if err := read(header[:]); err != nil {
		return fmt.Errorf("read protected SQLite WAL header: %w", err)
	}
	sum, err := validateWALHeader(header[:], int(r.pageSize))
	if err != nil {
		return err
	}
	frame := make([]byte, walFrameHeaderBytes+r.pageSize)
	if stats != nil {
		stats.PeakBytes = max(stats.PeakBytes, int64(walPageReadBuffer+len(frame)))
	}
	var pending map[uint32]int64
	var sawCurrentFrame, auditOnly bool
	frameSize := int64(len(frame))
	for offset := int64(walHeaderBytes); offset <= length-frameSize; offset += frameSize {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if err := read(frame); err != nil {
			return fmt.Errorf("read protected SQLite WAL frame at %d: %w", offset, err)
		}
		if auditOnly {
			// These fields are only vetoes. Never restart the checksum
			// chain or use any page from this suffix.
			if !bytes.Equal(header[16:24], frame[8:16]) {
				break
			}
			if binary.BigEndian.Uint32(frame) == 0 {
				return fmt.Errorf("%w: WAL frame with page zero at %d after first-frame checksum failure", ErrInvalidWAL, offset)
			}
			if binary.BigEndian.Uint32(frame[4:8]) != 0 {
				return fmt.Errorf("%w: possible commit at WAL frame %d after first-frame checksum failure", ErrInvalidWAL, offset)
			}
			continue
		}
		page, pages, current, err := validateWALFrame(&sum, header[16:24], frame, offset)
		if err != nil {
			// Preserve recovery from a verified prefix. With no prefix,
			// SQLite can still have overwritten a spilled first frame in
			// an uncommitted transaction. Require that every complete
			// frame in its generation has no commit marker.
			if r.frames != nil && errors.Is(err, ErrInvalidWAL) {
				break
			}
			if !errors.Is(err, errWALFrameChecksum) {
				return err
			}
			if sawCurrentFrame {
				break
			}
			if binary.BigEndian.Uint32(frame[4:8]) != 0 {
				return err
			}
			auditOnly = true
			continue
		}
		if !current {
			break
		}
		sawCurrentFrame = true
		if pending == nil {
			pending = make(map[uint32]int64)
		}
		pending[page] = offset + walFrameHeaderBytes
		if pages != 0 {
			r.size = int64(pages) * r.pageSize
			if r.frames == nil {
				r.frames, pending = pending, nil
			} else {
				for pg, pos := range pending {
					r.frames[pg] = pos
				}
				clear(pending)
			}
		}
	}
	return nil
}

func (r *pageView) indexWALPinned(limit int64, pin *walPin, stats *CaptureStats) error {
	attempt := walReadAttempt{ReaderAt: r.wal}
	input := bufio.NewReaderSize(io.NewSectionReader(&attempt, 0, limit), walPageReadBuffer)
	read := func(p []byte) error {
		_, err := io.ReadFull(input, p)
		if attempt.err != nil {
			return attempt.err
		}
		if err != nil {
			return err
		}
		return r.ctx.Err()
	}
	var header [walHeaderBytes]byte
	if err := read(header[:]); err != nil {
		return fmt.Errorf("read protected SQLite WAL header: %w", err)
	}
	sum, err := validateWALHeader(header[:], int(r.pageSize))
	if err != nil {
		return err
	}
	if !bytes.Equal(header[16:24], pin.salt[:]) {
		return errWALPinMismatch
	}
	frame := make([]byte, walFrameHeaderBytes+r.pageSize)
	if stats != nil {
		stats.PeakBytes = max(stats.PeakBytes, int64(walPageReadBuffer+len(frame)))
	}
	var pending map[uint32]int64
	frameSize := int64(len(frame))
	var committedPages uint32
	for idx := uint32(0); idx < pin.mxFrame; idx++ {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		offset := int64(walHeaderBytes) + int64(idx)*frameSize
		if err := read(frame); err != nil {
			return fmt.Errorf("read protected SQLite WAL frame at %d: %w", offset, err)
		}
		page, pages, current, err := validateWALFrame(&sum, pin.salt[:], frame, offset)
		if err != nil || !current {
			return errWALPinMismatch
		}
		if pending == nil {
			pending = make(map[uint32]int64)
		}
		pending[page] = offset + walFrameHeaderBytes
		if pages != 0 {
			committedPages = pages
			if r.frames == nil {
				r.frames, pending = pending, nil
			} else {
				for pg, pos := range pending {
					r.frames[pg] = pos
				}
				clear(pending)
			}
		}
	}
	if len(pending) != 0 || sum.left != pin.frameCksum[0] || sum.right != pin.frameCksum[1] {
		return errWALPinMismatch
	}
	if pin.nPage > 0 && committedPages != pin.nPage {
		return errWALPinMismatch
	}
	r.size = int64(committedPages) * r.pageSize
	return nil
}

func (r *pageView) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative read offset", ErrInvalidSnapshot)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.size {
		return 0, io.EOF
	}
	requested := len(p)
	p = p[:min(int64(len(p)), r.size-off)]
	n := 0
	for n < len(p) {
		if err := r.ctx.Err(); err != nil {
			return n, err
		}
		offset := off + int64(n)
		inPage := offset % r.pageSize
		block := p[n : n+min(len(p)-n, int(r.pageSize-inPage))]
		var read int
		var err error
		if pos, ok := r.frames[uint32(offset/r.pageSize+1)]; ok {
			read, err = r.wal.ReadAt(block, pos+inPage)
		} else if offset < r.mainSize {
			read, err = r.main.ReadAt(block, offset)
		} else {
			// A committed extension may leave unallocated pages outside main.
			clear(block)
			read = len(block)
		}
		// SQLite sees a rollback-mode header on this virtual pathname. WAL
		// has already been overlaid; it must not probe any real sidecars.
		for i := int64(18); i < 20; i++ {
			if j := i - offset; j >= 0 && j < int64(read) {
				block[j] = 1
			}
		}
		n += read
		if err != nil {
			return n, err
		}
		if read != len(block) {
			return n, io.ErrUnexpectedEOF
		}
	}
	if n != requested {
		return n, io.EOF
	}
	return n, nil
}
