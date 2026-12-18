//go:build windows

package sqliteengine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const (
	winSHMBase       = 120
	winWALCkptLock   = winSHMBase + 1 // 121: blocks checkpoints from altering main DB
	winWALRecovLock  = winSHMBase + 2 // 122: blocks WAL-index recovery
	winWALReadLock0  = winSHMBase + 3 // 123: slots 1..4 sit at 124..127
	winSHMDMS        = winSHMBase + 8 // 128: dead man's switch held by active WAL connections
	liveWALRetryStep = 15 * time.Millisecond
)

var (
	errLiveWALUnavailable = errors.New("SQLite live WAL sidecars unavailable")
	errLiveWALWriterGone  = errors.New("SQLite live WAL writer released database")
	errLiveWALTimedOut    = errors.New("SQLite live WAL read-lock wait timed out")
)

func lockSHMByteNonBlocking(handle windows.Handle, offset uint32, exclusive bool) (bool, error) {
	var ov windows.Overlapped
	ov.Offset = offset
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	err := windows.LockFileEx(handle, flags, 0, 1, 0, &ov)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return false, err
}

func unlockSHMByte(handle windows.Handle, offset uint32) error {
	var ov windows.Overlapped
	ov.Offset = offset
	return windows.UnlockFileEx(handle, 0, 1, 0, &ov)
}

func releaseSHMLocks(handle windows.Handle, offsets []uint32) error {
	var err error
	for i := len(offsets) - 1; i >= 0; i-- {
		if uErr := unlockSHMByte(handle, offsets[i]); uErr != nil {
			err = errors.Join(err, uErr)
		}
	}
	return err
}

func lockLiveSnapshotAncestors(path, nativeParent string) (handles []windows.Handle, err error) {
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
			// Permit concurrent WAL writes inside conversations while still
			// excluding delete/rename sharing and verifying canonical path.
			access = windows.GENERIC_READ
		}
		handle, err := snapshotOpen(parent, access, share, windows.FILE_FLAG_BACKUP_SEMANTICS)
		if err != nil {
			return handles, err
		}
		handles = append(handles, handle)
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
			return handles, &os.PathError{Op: "inspect live SQLite ancestor", Path: parent, Err: err}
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

func openLiveWALMember(path string, onOpen func()) (*lockedSnapshotFile, error) {
	handle, err := snapshotOpen(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, 0)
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

func refreshSnapshotFileLength(f *lockedSnapshotFile) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.file.Fd()), &info); err != nil {
		return &os.PathError{Op: "stat pinned SQLite member", Path: f.file.Name(), Err: err}
	}
	f.length = uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow)
	return nil
}

func readSHMInfo(shm *lockedSnapshotFile) (walSHMInfo, error) {
	var raw [walSHMInfoBytes]byte
	n, err := shm.file.ReadAt(raw[:], 0)
	if err == io.EOF && n == len(raw) {
		err = nil
	}
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return walSHMInfo{}, errSHMRetryable
		}
		return walSHMInfo{}, err
	}
	return parseWalSHMInfo(raw[:])
}

func liveWALWaitBudget(opts FreezeOptions) time.Duration {
	if opts.LiveWALTimeout > 0 {
		return opts.LiveWALTimeout
	}
	return defaultLiveWALTimeout
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func withLiveWALFiles(
	ctx context.Context,
	path string,
	opts FreezeOptions,
	journalCheck snapshotJournalCheck,
	read func(main, wal *lockedSnapshotFile, pin *walPin) error,
) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsLocal(filepath.Base(path)) {
		return fmt.Errorf("%w: invalid database basename", ErrUnsafeSnapshot)
	}
	if opts.NativeParent != "" {
		dir := filepath.Dir(path)
		if !filepath.IsAbs(opts.NativeParent) || !strings.EqualFold(filepath.Dir(dir), opts.NativeParent) ||
			!strings.EqualFold(filepath.Base(dir), "conversations") {
			return fmt.Errorf("%w: expected immediate conversations directory under the authorized profile", ErrUnsafeSnapshot)
		}
	}
	parents, err := lockLiveSnapshotAncestors(path, opts.NativeParent)
	if err != nil {
		return err
	}
	defer closeSnapshotAncestors(parents, &err)

	mainFile, err := openLiveWALMember(path, nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return errLiveWALUnavailable
		}
		return err
	}
	defer closeSnapshotFile(mainFile, &err)

	if opts.ExactPath {
		canonical, err := canonicalSnapshotPath(windows.Handle(mainFile.file.Fd()))
		if err != nil {
			return err
		}
		if !strings.EqualFold(canonical, path) {
			return fmt.Errorf("%w: SQLite main file has a different canonical name", ErrUnsafeSnapshot)
		}
	}

	journal, err := inactiveSnapshotJournal(path+"-journal", opts.NativeParent == "", journalCheck, opts.Stats)
	if err != nil {
		return err
	}
	defer closeSnapshotFile(journal, &err)

	walFile, err := openLiveWALMember(path+"-wal", nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return errLiveWALUnavailable
		}
		return err
	}
	defer closeSnapshotFile(walFile, &err)

	shmFile, err := openLiveWALMember(path+"-shm", nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return errLiveWALUnavailable
		}
		return err
	}
	defer closeSnapshotFile(shmFile, &err)

	shmHandle := windows.Handle(shmFile.file.Fd())
	deadline := time.Now().Add(liveWALWaitBudget(opts))
	countedOpen := false

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Probe dead man's switch: if an exclusive lock succeeds, no SQLite
		// WAL connection holds -shm anymore, so retry the cold snapshot path.
		dmsFree, probeErr := lockSHMByteNonBlocking(shmHandle, winSHMDMS, true)
		if probeErr != nil {
			return fmt.Errorf("probe live SQLite WAL DMS: %w", probeErr)
		}
		if dmsFree {
			_ = unlockSHMByte(shmHandle, winSHMDMS)
			return errLiveWALWriterGone
		}

		var held []uint32
		retryable := false
		var attemptErr error

		acquireShared := func(offset uint32) bool {
			ok, lockErr := lockSHMByteNonBlocking(shmHandle, offset, false)
			if lockErr != nil {
				attemptErr = fmt.Errorf("lock live SQLite WAL byte %d: %w", offset, lockErr)
				return false
			}
			if !ok {
				retryable = true
				return false
			}
			held = append(held, offset)
			return true
		}

		// Acquire shared locks in non-blocking hierarchical order:
		// DMS (keep -shm alive), CKPT (freeze main DB), RECOVER (block index rebuild).
		if acquireShared(winSHMDMS) && acquireShared(winWALCkptLock) && acquireShared(winWALRecovLock) {
			info, hdrErr := readSHMInfo(shmFile)
			if errors.Is(hdrErr, errSHMRetryable) {
				retryable = true
			} else if hdrErr != nil {
				attemptErr = hdrErr
			} else {
				preferred := info.pickReadSlot()
				slots := []uint32{preferred, 4, 3, 2, 1}
				lockedRead := false
				seen := uint8(0)
				for _, slot := range slots {
					bit := uint8(1 << slot)
					if seen&bit != 0 {
						continue
					}
					seen |= bit
					ok, lockErr := lockSHMByteNonBlocking(shmHandle, winWALReadLock0+slot, false)
					if lockErr != nil {
						attemptErr = fmt.Errorf("lock live SQLite WAL read slot %d: %w", slot, lockErr)
						break
					}
					if ok {
						held = append(held, winWALReadLock0+slot)
						lockedRead = true
						break
					}
				}
				if attemptErr == nil && !lockedRead {
					retryable = true
				}
				if lockedRead {
					// Re-read WalIndexHdr and file sizes AFTER holding all four
					// shared locks so any walRestartLog that occurred before the
					// read lock is observed and file sizes cover pin.mxFrame.
					info, hdrErr = readSHMInfo(shmFile)
					if errors.Is(hdrErr, errSHMRetryable) {
						retryable = true
					} else if hdrErr != nil {
						attemptErr = hdrErr
					} else if err := refreshSnapshotFileLength(mainFile); err != nil {
						attemptErr = err
					} else if err := refreshSnapshotFileLength(walFile); err != nil {
						attemptErr = err
					} else {
						if opts.Stats != nil && !countedOpen {
							opts.Stats.Opened++
							countedOpen = true
						}
						pin := info.hdr.pin()
						readErr := read(mainFile, walFile, &pin)
						if errors.Is(readErr, errWALPinMismatch) {
							retryable = true
						} else {
							attemptErr = readErr
						}
					}
				}
			}
		}

		unlockErr := releaseSHMLocks(shmHandle, held)
		if !retryable {
			return errors.Join(attemptErr, unlockErr)
		}
		if unlockErr != nil {
			return unlockErr
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errLiveWALTimedOut
		}
		if err := sleepWithContext(ctx, min(liveWALRetryStep, remaining)); err != nil {
			return err
		}
	}
}
