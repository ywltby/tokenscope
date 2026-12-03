//go:build windows

package sqliteengine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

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
func lockSnapshotAncestors(path string) (handles []windows.Handle, err error) {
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
		handle, err := snapshotOpen(parent, windows.FILE_READ_ATTRIBUTES,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.FILE_FLAG_BACKUP_SEMANTICS)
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

func openSnapshotMember(path string) (*lockedSnapshotFile, error) {
	handle, err := snapshotOpen(path, windows.GENERIC_READ, windows.FILE_SHARE_READ, 0)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return nil, snapshotSharingError(path, err)
	}
	if err != nil {
		return nil, err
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

func optionalSnapshotMember(path string) (*lockedSnapshotFile, error) {
	file, err := openSnapshotMember(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return file, err
}

func emptySnapshotJournal(path string) (*lockedSnapshotFile, error) {
	file, err := optionalSnapshotMember(path)
	if err != nil || file == nil {
		return file, err
	}
	if file.length != 0 {
		return nil, errors.Join(fmt.Errorf("%w: %s", ErrHotJournal, path), file.file.Close())
	}
	return file, nil
}

func readSnapshotMember(file *lockedSnapshotFile) ([]byte, error) {
	if file == nil {
		return nil, nil
	}
	raw := make([]byte, int(file.length))
	if _, err := io.ReadFull(file.file, raw); err != nil {
		return nil, fmt.Errorf("read frozen SQLite member %s: %w", file.file.Name(), err)
	}
	return raw, nil
}

func withFrozenSnapshotFiles(path string, read func(main, wal *lockedSnapshotFile) error) (err error) {
	if !filepath.IsLocal(filepath.Base(path)) {
		return fmt.Errorf("%w: invalid database basename", ErrUnsafeSnapshot)
	}
	parents, err := lockSnapshotAncestors(path)
	if err != nil {
		return err
	}
	defer closeSnapshotAncestors(parents, &err)
	main, err := openSnapshotMember(path)
	if err != nil {
		return err
	}
	defer closeSnapshotFile(main, &err)
	journal, err := emptySnapshotJournal(path + "-journal")
	if err != nil {
		return err
	}
	defer func() { closeSnapshotFile(journal, &err) }()
	walFile, err := optionalSnapshotMember(path + "-wal")
	if err != nil {
		return err
	}
	defer closeSnapshotFile(walFile, &err)
	// No rollback journal at the first check, and no WAL: recheck the
	// journal before reading a potentially dirty main image.
	if walFile == nil && journal == nil {
		journal, err = emptySnapshotJournal(path + "-journal")
		if err != nil {
			return err
		}
	}
	return read(main, walFile)
}

func captureFrozen(path string, limit uint64) (db, wal []byte, err error) {
	err = withFrozenSnapshotFiles(path, func(main, walFile *lockedSnapshotFile) error {
		var walBytes uint64
		if walFile != nil {
			walBytes = walFile.length
		}
		if main.length > limit || walBytes > limit-main.length {
			return fmt.Errorf("%w: main=%d WAL=%d limit=%d", ErrSnapshotTooLarge, main.length, walBytes, limit)
		}
		var readErr error
		db, readErr = readSnapshotMember(main)
		if readErr != nil {
			return readErr
		}
		wal, readErr = readSnapshotMember(walFile)
		return readErr
	})
	if err != nil {
		return nil, nil, err
	}
	return db, wal, nil
}

func frozenUserVersion(path string) (version int64, err error) {
	err = withFrozenSnapshotFiles(path, func(main, wal *lockedSnapshotFile) error {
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
