//go:build windows

package sqliteengine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type lockedSnapshotFile struct {
	file   *os.File
	length uint64
}

func closeSnapshotFile(file *lockedSnapshotFile, err *error) {
	if file != nil {
		if closeErr := file.file.Close(); closeErr != nil {
			*err = errors.Join(*err, closeErr)
		}
	}
}

func snapshotWinName(path string) (*uint16, error) {
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if unc, ok := strings.CutPrefix(path, `\\`); ok {
			path = `\\?\UNC\` + unc
		} else {
			path = `\\?\` + path
		}
	}
	return windows.UTF16PtrFromString(path)
}

func snapshotOpen(path string, access, share, flags uint32) (windows.Handle, error) {
	name, err := snapshotWinName(path)
	if err == nil {
		var handle windows.Handle
		handle, err = windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING,
			flags|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err == nil {
			return handle, nil
		}
	}
	return 0, &os.PathError{Op: "open frozen SQLite source", Path: path, Err: err}
}

// Hold every ordinary ancestor without delete sharing. FILE_FLAG_OPEN_REPARSE_POINT
// only applies to the last path component of each open. The held handles keep an
// intermediate directory from being replaced on the way to the next component.
func lockSnapshotAncestors(path, nativeParent string) (handles []windows.Handle, err error) {
	var parents []string
	for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
		parents = append(parents, parent)
		if filepath.Dir(parent) == parent {
			break
		}
	}
	defer func() {
		if err != nil {
			closeSnapshotAncestors(handles, &err)
			handles = nil
		}
	}()
	for i := len(parents) - 1; i >= 0; i-- {
		parent := parents[i]
		access, share := uint32(windows.FILE_READ_ATTRIBUTES), uint32(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
		nativeDir := i == 0 && nativeParent != ""
		if nativeDir {
			access, share = windows.GENERIC_READ, windows.FILE_SHARE_READ
		}
		handle, err := snapshotOpen(parent, access, share, windows.FILE_FLAG_BACKUP_SEMANTICS)
		if err != nil {
			return handles, err
		}
		handles = append(handles, handle)
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
			return handles, &os.PathError{Op: "inspect frozen SQLite ancestor", Path: parent, Err: err}
		}
		if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return handles, fmt.Errorf("%w: directory %s", ErrUnsafeSnapshot, parent)
		}
		if nativeDir {
			canonical, err := canonicalSnapshotPath(handle)
			if err != nil {
				return handles, err
			}
			if !strings.EqualFold(filepath.Dir(canonical), nativeParent) || !strings.EqualFold(filepath.Base(canonical), "conversations") {
				return handles, fmt.Errorf("%w: conversations directory is not in the authorized profile", ErrUnsafeSnapshot)
			}
		}
	}
	return handles, nil
}

func closeSnapshotAncestors(handles []windows.Handle, err *error) {
	for i := len(handles) - 1; i >= 0; i-- {
		if closeErr := windows.CloseHandle(handles[i]); closeErr != nil {
			*err = errors.Join(*err, closeErr)
		}
	}
}

func snapshotMemberInfo(handle windows.Handle, path string) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	kind, err := windows.GetFileType(handle)
	if err != nil {
		return info, &os.PathError{Op: "inspect frozen SQLite member", Path: path, Err: err}
	}
	if kind != windows.FILE_TYPE_DISK {
		return info, fmt.Errorf("%w: not a disk file %s", ErrUnsafeSnapshot, path)
	}
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return info, &os.PathError{Op: "inspect frozen SQLite member", Path: path, Err: err}
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return info, fmt.Errorf("%w: reparse point or directory %s", ErrUnsafeSnapshot, path)
	}
	return info, nil
}

// A path can report ERROR_SHARING_VIOLATION even when it is a hard link.
// Attribute-only verification reconciles that before the caller sees a
// retryable error. No reader is constructed from this permissive handle.
func snapshotSharingError(path string, initial error) error {
	handle, err := snapshotOpen(path, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_FLAG_BACKUP_SEMANTICS)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrSharingViolation, initial)
	}
	if err != nil {
		return fmt.Errorf("inspect busy SQLite member: %w", err)
	}
	info, infoErr := snapshotMemberInfo(handle, path)
	if err := errors.Join(infoErr, windows.CloseHandle(handle)); err != nil {
		return err
	}
	if info.NumberOfLinks > 1 {
		return fmt.Errorf("%w: %s has %d links", ErrUnsafeSnapshot, path, info.NumberOfLinks)
	}
	return fmt.Errorf("%w: %w", ErrSharingViolation, initial)
}

func openSnapshotMember(path string, classifySharing bool, onOpen func()) (*lockedSnapshotFile, error) {
	handle, err := snapshotOpen(path, windows.GENERIC_READ, windows.FILE_SHARE_READ, 0)
	if classifySharing && errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return nil, snapshotSharingError(path, err)
	}
	if err != nil {
		return nil, err
	}
	if onOpen != nil {
		onOpen()
	}
	info, err := snapshotMemberInfo(handle, path)
	if err == nil && info.NumberOfLinks != 1 {
		err = fmt.Errorf("%w: %s has %d links", ErrUnsafeSnapshot, path, info.NumberOfLinks)
	}
	if err != nil {
		return nil, errors.Join(err, windows.CloseHandle(handle))
	}
	return &lockedSnapshotFile{
		file:   os.NewFile(uintptr(handle), path),
		length: uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow),
	}, nil
}

func optionalSnapshotMember(path string, classifySharing bool) (*lockedSnapshotFile, error) {
	file, err := openSnapshotMember(path, classifySharing, nil)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return file, err
}

type snapshotJournalCheck uint8

const (
	clearedJournalHeader snapshotJournalCheck = iota
	sqliteJournalFirstByte
)

func inactiveSnapshotJournal(path string, classifySharing bool, check snapshotJournalCheck, stats *CaptureStats) (*lockedSnapshotFile, error) {
	file, err := optionalSnapshotMember(path, classifySharing)
	if err != nil || file == nil || file.length == 0 {
		return file, err
	}
	// The general capture requires a cleared PERSIST header, possibly
	// shortened by journal_size_limit. The pinned paged view instead uses
	// SQLite's pager probe: before a journal becomes valid its first byte
	// is zero, even if the remaining header already contains metadata.
	var header, cleared [28]byte
	limit := uint64(len(header))
	if check == sqliteJournalFirstByte {
		limit = 1
	}
	prefix := header[:min(file.length, limit)]
	n, readErr := file.file.ReadAt(prefix, 0)
	if stats != nil {
		stats.BytesRead += int64(n)
		stats.PeakBytes = max(stats.PeakBytes, int64(len(header)))
	}
	if readErr == nil && n != len(prefix) {
		readErr = io.ErrUnexpectedEOF
	}
	if readErr != nil {
		return nil, errors.Join(fmt.Errorf("read protected SQLite rollback journal header %s: %w", path, readErr), file.file.Close())
	}
	if header == cleared {
		return file, nil
	}
	return nil, errors.Join(fmt.Errorf("%w: %s", ErrHotJournal, path), file.file.Close())
}

func readSnapshotMember(file *lockedSnapshotFile, stats *CaptureStats, retained int) ([]byte, error) {
	if file == nil {
		return nil, nil
	}
	raw := make([]byte, int(file.length))
	n, err := io.ReadFull(file.file, raw)
	if stats != nil {
		stats.BytesRead += int64(n)
		stats.PeakBytes = max(stats.PeakBytes, int64(retained)+int64(cap(raw)))
	}
	if err != nil {
		return nil, fmt.Errorf("read frozen SQLite member %s: %w", file.file.Name(), err)
	}
	return raw, nil
}

func canonicalSnapshotPath(handle windows.Handle) (string, error) {
	buf := make([]uint16, 260)
	for {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", fmt.Errorf("%w: resolve final SQLite path: %v", ErrUnsafeSnapshot, err)
		}
		if int(n) >= len(buf) {
			buf = make([]uint16, int(n)+1)
			continue
		}
		name := windows.UTF16ToString(buf[:n])
		if rest, ok := strings.CutPrefix(name, `\\?\UNC\`); ok {
			return `\\` + rest, nil
		}
		if rest, ok := strings.CutPrefix(name, `\\?\`); ok {
			return rest, nil
		}
		return "", fmt.Errorf("%w: no canonical DOS drive or share name for SQLite source", ErrUnsafeSnapshot)
	}
}

func withFrozenSnapshotFiles(path string, opts FreezeOptions, journalCheck snapshotJournalCheck, read func(main, wal *lockedSnapshotFile) error) (err error) {
	if !filepath.IsLocal(filepath.Base(path)) {
		return fmt.Errorf("%w: invalid database basename", ErrUnsafeSnapshot)
	}
	classifySharing := opts.NativeParent == ""
	if !classifySharing {
		dir := filepath.Dir(path)
		if !filepath.IsAbs(opts.NativeParent) || !strings.EqualFold(filepath.Dir(dir), opts.NativeParent) ||
			!strings.EqualFold(filepath.Base(dir), "conversations") {
			return fmt.Errorf("%w: expected immediate conversations directory under the authorized profile", ErrUnsafeSnapshot)
		}
	}
	parents, err := lockSnapshotAncestors(path, opts.NativeParent)
	if err != nil {
		return err
	}
	defer closeSnapshotAncestors(parents, &err)
	var onOpen func()
	if opts.Stats != nil {
		opts.Stats.Attempted++
		onOpen = func() { opts.Stats.Opened++ }
	}
	main, err := openSnapshotMember(path, classifySharing, onOpen)
	if err != nil {
		return err
	}
	defer closeSnapshotFile(main, &err)
	if opts.ExactPath {
		canonical, err := canonicalSnapshotPath(windows.Handle(main.file.Fd()))
		if err != nil {
			return err
		}
		if !strings.EqualFold(canonical, path) {
			return fmt.Errorf("%w: SQLite main file has a different canonical name", ErrUnsafeSnapshot)
		}
	}
	journal, err := inactiveSnapshotJournal(path+"-journal", classifySharing, journalCheck, opts.Stats)
	if err != nil {
		return err
	}
	defer func() { closeSnapshotFile(journal, &err) }()
	walFile, err := optionalSnapshotMember(path+"-wal", classifySharing)
	if err != nil {
		return err
	}
	defer closeSnapshotFile(walFile, &err)
	// No rollback journal at the first check, and no WAL: recheck the
	// journal before reading a potentially dirty main image.
	if walFile == nil && journal == nil {
		journal, err = inactiveSnapshotJournal(path+"-journal", classifySharing, journalCheck, opts.Stats)
		if err != nil {
			return err
		}
	}
	return read(main, walFile)
}

func withExternalSnapshotFiles(
	ctx context.Context,
	path string,
	opts FreezeOptions,
	journalCheck snapshotJournalCheck,
	read func(main, wal *lockedSnapshotFile, pin *walPin) error,
) error {
	coldErr := withFrozenSnapshotFiles(path, opts, journalCheck, func(main, wal *lockedSnapshotFile) error {
		return read(main, wal, nil)
	})
	if coldErr == nil || !opts.AllowLiveWAL {
		return coldErr
	}
	if !errors.Is(coldErr, ErrSharingViolation) && !errors.Is(coldErr, windows.ERROR_SHARING_VIOLATION) {
		return coldErr
	}
	liveErr := withLiveWALFiles(ctx, path, opts, journalCheck, read)
	if liveErr == nil {
		return nil
	}
	if errors.Is(liveErr, errLiveWALWriterGone) {
		// Writer exited between cold open and DMS probe; retry cold path once.
		return withFrozenSnapshotFiles(path, opts, journalCheck, func(main, wal *lockedSnapshotFile) error {
			return read(main, wal, nil)
		})
	}
	if errors.Is(liveErr, errLiveWALUnavailable) || errors.Is(liveErr, errLiveWALTimedOut) {
		return coldErr
	}
	return liveErr
}

func readSnapshotPrefix(file *lockedSnapshotFile, length int, stats *CaptureStats, retained int) ([]byte, error) {
	if file == nil || length == 0 {
		return nil, nil
	}
	raw := make([]byte, length)
	n, err := io.ReadFull(io.NewSectionReader(file.file, 0, int64(length)), raw)
	if stats != nil {
		stats.BytesRead += int64(n)
		stats.PeakBytes = max(stats.PeakBytes, int64(retained)+int64(cap(raw)))
	}
	if err != nil {
		return nil, fmt.Errorf("read pinned SQLite member %s: %w", file.file.Name(), err)
	}
	return raw, nil
}

func captureFrozen(ctx context.Context, path string, limit uint64, opts FreezeOptions) (key string, db, wal []byte, pin *walPin, err error) {
	err = withExternalSnapshotFiles(ctx, path, opts, clearedJournalHeader, func(main, walFile *lockedSnapshotFile, activePin *walPin) error {
		canonical, err := canonicalSnapshotPath(windows.Handle(main.file.Fd()))
		if err != nil {
			return err
		}
		if activePin == nil {
			var walBytes uint64
			if walFile != nil {
				walBytes = walFile.length
			}
			if main.length > limit || walBytes > limit-main.length {
				return &SnapshotLimitError{Actual: main.length + walBytes, Limit: limit}
			}
			key = strings.ToLower(canonical)
			db, err = readSnapshotMember(main, opts.Stats, 0)
			if err != nil {
				return err
			}
			wal, err = readSnapshotMember(walFile, opts.Stats, cap(db))
			pin = nil
			return err
		}
		if main.length > limit {
			return &SnapshotLimitError{Actual: main.length, Limit: limit}
		}
		dbBuf, err := readSnapshotPrefix(main, int(main.length), opts.Stats, 0)
		if err != nil {
			return err
		}
		pageSize := snapshotPageSize(dbBuf)
		if pageSize == 0 {
			return fmt.Errorf("%w: main database page format", ErrInvalidSnapshot)
		}
		walLimit, ok := activePin.walBytes(int64(pageSize))
		if !ok {
			return errWALPinMismatch
		}
		if uint64(walLimit) > limit-main.length {
			return &SnapshotLimitError{Actual: main.length + uint64(walLimit), Limit: limit}
		}
		if walLimit > 0 && (walFile == nil || walFile.length < uint64(walLimit)) {
			return errWALPinMismatch
		}
		walBuf, err := readSnapshotPrefix(walFile, int(walLimit), opts.Stats, cap(dbBuf))
		if err != nil {
			return err
		}
		if err := verifyPinnedWALBytes(dbBuf, walBuf, activePin); err != nil {
			return err
		}
		pinCopy := *activePin
		key, db, wal, pin = strings.ToLower(canonical), dbBuf, walBuf, &pinCopy
		return nil
	})
	if err != nil {
		return "", nil, nil, nil, err
	}
	return key, db, wal, pin, nil
}

func frozenUserVersion(path string) (version int64, err error) {
	err = withFrozenSnapshotFiles(path, FreezeOptions{}, clearedJournalHeader, func(main, wal *lockedSnapshotFile) error {
		var reader io.ReaderAt
		var length int64
		if wal != nil {
			reader, length = wal.file, int64(wal.length)
		}
		var readErr error
		version, readErr = userVersionFromFrozen(main.file, int64(main.length), reader, length)
		return readErr
	})
	return version, err
}

func withProtectedPages(ctx context.Context, path string, opts FreezeOptions, visit func(ProtectedSnapshotInfo, io.ReaderAt, io.ReaderAt, int64, int64, *walPin) error) error {
	return withExternalSnapshotFiles(ctx, path, opts, sqliteJournalFirstByte, func(main, wal *lockedSnapshotFile, pin *walPin) error {
		canonical, err := canonicalSnapshotPath(windows.Handle(main.file.Fd()))
		if err != nil {
			return err
		}
		var walReader io.ReaderAt
		var walSize uint64
		if wal != nil {
			walReader, walSize = wal.file, wal.length
		}
		if main.length > math.MaxInt64 || walSize > math.MaxInt64 {
			return fmt.Errorf("%w: file length cannot be represented", ErrInvalidSnapshot)
		}
		reportedSize := main.length + walSize
		if pin != nil {
			var header [sqliteHeaderBytes]byte
			if _, err := main.file.ReadAt(header[:], 0); err == nil {
				if ps := int64(snapshotHeaderPageSize(header[:])); ps > 0 {
					if wl, ok := pin.walBytes(ps); ok {
						reportedSize = main.length + uint64(wl)
					}
				}
			}
		}
		info := ProtectedSnapshotInfo{Key: strings.ToLower(canonical), SizeBytes: reportedSize}
		h := windows.Handle(main.file.Fd())
		var id struct {
			Volume uint64
			ID     [16]byte
		}
		var attrs windows.ByHandleFileInformation
		if windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))) == nil && id.ID != [16]byte{} && windows.GetFileInformationByHandle(h, &attrs) == nil {
			info.FileIdentity = fmt.Sprintf("%x:%x:%d", id.Volume, id.ID, attrs.CreationTime.Nanoseconds())
		}
		return visit(info, main.file, walReader, int64(main.length), int64(walSize), pin)
	})
}
