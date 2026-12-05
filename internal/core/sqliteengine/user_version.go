package sqliteengine

import (
	"encoding/binary"
	"fmt"
	"io"
)

// ReadFrozenUserVersion inspects a SQLite main header and the committed Page 1
// frames of an optional WAL under the frozen read guard. It never opens a
// SQLite connection to the original pathname or reads the main file body.
func ReadFrozenUserVersion(path string) (int64, error) {
	path, err := absoluteDBPath(path)
	if err != nil {
		return 0, err
	}
	return frozenUserVersion(path)
}

const sqliteHeaderBytes = 100

func userVersionFromFrozen(main io.ReaderAt, mainLength int64, wal io.ReaderAt, walLength int64) (int64, error) {
	if mainLength == 0 && walLength == 0 {
		// SQLite treats an existing zero-byte database as uninitialized.
		return 0, nil
	}
	var mainHeader [sqliteHeaderBytes]byte
	if mainLength < sqliteHeaderBytes {
		return 0, fmt.Errorf("%w: truncated main database header", ErrInvalidSnapshot)
	}
	if _, err := main.ReadAt(mainHeader[:], 0); err != nil {
		return 0, fmt.Errorf("read frozen SQLite main header: %w", err)
	}
	pageSize := snapshotHeaderPageSize(mainHeader[:])
	if pageSize == 0 || mainLength%int64(pageSize) != 0 {
		return 0, fmt.Errorf("%w: main database page format", ErrInvalidSnapshot)
	}
	version := func(header []byte) int64 {
		return int64(int32(binary.BigEndian.Uint32(header[60:64])))
	}
	if walLength < walHeaderBytes {
		return version(mainHeader[:]), nil
	}
	var walHeader [walHeaderBytes]byte
	if _, err := wal.ReadAt(walHeader[:], 0); err != nil {
		return 0, fmt.Errorf("read frozen SQLite WAL header: %w", err)
	}
	sum, err := validateWALHeader(walHeader[:], pageSize)
	if err != nil {
		return 0, err
	}
	frame := make([]byte, walFrameHeaderBytes+pageSize)
	pending, committed := mainHeader, mainHeader
	for offset := int64(walHeaderBytes); offset <= walLength-int64(len(frame)); offset += int64(len(frame)) {
		if _, err := wal.ReadAt(frame, offset); err != nil {
			return 0, fmt.Errorf("read frozen SQLite WAL frame at %d: %w", offset, err)
		}
		page, pages, current, err := validateWALFrame(&sum, walHeader[16:24], frame, offset)
		if err != nil {
			return 0, err
		}
		if !current {
			break
		}
		if page == 1 {
			copy(pending[:], frame[walFrameHeaderBytes:])
		}
		if pages != 0 {
			committed = pending
		}
	}
	if snapshotHeaderPageSize(committed[:]) != pageSize {
		return 0, fmt.Errorf("%w: committed WAL Page 1 format", ErrInvalidSnapshot)
	}
	return version(committed[:]), nil
}
