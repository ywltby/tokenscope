package sqliteengine

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

const (
	walHeaderBytes      = 32
	walFrameHeaderBytes = 24
	walFormatVersion    = 3_007_000
)

var errWALFrameChecksum = fmt.Errorf("%w: checksum of complete current-generation WAL frame", ErrInvalidWAL)

func snapshotHeaderPageSize(header []byte) int {
	if len(header) < 100 || !bytes.HasPrefix(header, []byte("SQLite format 3\x00")) {
		return 0
	}
	size := int(binary.BigEndian.Uint16(header[16:18]))
	if size == 1 {
		size = 65536
	}
	if size < 512 || size&(size-1) != 0 ||
		(header[18] != 1 && header[18] != 2) || (header[19] != 1 && header[19] != 2) {
		return 0
	}
	return size
}

func snapshotPageSize(image []byte) int {
	size := snapshotHeaderPageSize(image)
	if size == 0 || len(image)%size != 0 {
		return 0
	}
	return size
}

type walChecksum struct {
	left, right uint32
	order       binary.ByteOrder
}

func (sum *walChecksum) add(data []byte) {
	for offset := 0; offset < len(data); offset += 8 {
		sum.left += sum.order.Uint32(data[offset:]) + sum.right
		sum.right += sum.order.Uint32(data[offset+4:]) + sum.left
	}
}

func (sum walChecksum) matches(expected []byte) bool {
	return sum.left == binary.BigEndian.Uint32(expected) &&
		sum.right == binary.BigEndian.Uint32(expected[4:])
}

// replaySnapshotWAL takes ownership of the captured main image. Only complete,
// current-generation committed frames alter it. SQLite requires checksum words
// selected by WAL magic, but writes stored checksums and frame metadata as BE.
func replaySnapshotWAL(db, wal []byte, maxBytes int64) ([]byte, error) {
	if int64(len(db)) > maxBytes {
		return nil, &SnapshotLimitError{Actual: uint64(len(db)), Limit: uint64(maxBytes)}
	}
	pageSize := snapshotPageSize(db)
	if pageSize == 0 {
		return nil, fmt.Errorf("%w: main database page format", ErrInvalidSnapshot)
	}
	// An interrupted header cannot contain a commit. If the header is
	// complete, validate it even when the WAL has no frames.
	if len(wal) < walHeaderBytes {
		return db, nil
	}
	sum, err := validateWALHeader(wal[:walHeaderBytes], pageSize)
	if err != nil {
		return nil, err
	}
	salt := wal[16:24]
	frameSize := walFrameHeaderBytes + pageSize
	var commitOffset, commitSize int
	for offset := walHeaderBytes; offset <= len(wal)-frameSize; offset += frameSize {
		frame := wal[offset : offset+frameSize]
		_, pages, current, err := validateWALFrame(&sum, salt, frame, int64(offset))
		if err != nil {
			return nil, err
		}
		if !current {
			break
		}
		if pages != 0 {
			size := int64(pages) * int64(pageSize)
			if size > maxBytes {
				return nil, &SnapshotLimitError{Actual: uint64(size), Limit: uint64(maxBytes)}
			}
			commitOffset, commitSize = offset+frameSize, int(size)
		}
	}
	if commitOffset == 0 {
		return db, nil
	}
	if commitSize > len(db) {
		grown := make([]byte, commitSize)
		copy(grown, db)
		db = grown
	} else {
		db = db[:commitSize]
	}
	for offset := walHeaderBytes; offset < commitOffset; offset += frameSize {
		frame := wal[offset : offset+frameSize]
		page := uint64(binary.BigEndian.Uint32(frame))
		if page <= uint64(len(db)/pageSize) {
			dst := (int(page) - 1) * pageSize
			copy(db[dst:dst+pageSize], frame[walFrameHeaderBytes:])
		}
	}
	if snapshotPageSize(db) != pageSize {
		return nil, fmt.Errorf("%w: replayed database page format", ErrInvalidWAL)
	}
	return db, nil
}

func validateWALHeader(header []byte, pageSize int) (walChecksum, error) {
	var sum walChecksum
	switch binary.BigEndian.Uint32(header) {
	case 0x377f0682:
		sum.order = binary.LittleEndian
	case 0x377f0683:
		sum.order = binary.BigEndian
	default:
		return sum, fmt.Errorf("%w: WAL checksum magic", ErrInvalidWAL)
	}
	if binary.BigEndian.Uint32(header[4:]) != walFormatVersion || binary.BigEndian.Uint32(header[8:]) != uint32(pageSize) {
		return sum, fmt.Errorf("%w: WAL version or page size", ErrInvalidWAL)
	}
	sum.add(header[:24])
	if !sum.matches(header[24:]) {
		return sum, fmt.Errorf("%w: WAL header checksum", ErrInvalidWAL)
	}
	return sum, nil
}

func validateWALFrame(sum *walChecksum, salt, frame []byte, offset int64) (page, commitPages uint32, current bool, err error) {
	if !bytes.Equal(salt, frame[8:16]) {
		// A reset can leave a complete obsolete generation behind.
		return 0, 0, false, nil
	}
	page = binary.BigEndian.Uint32(frame)
	if page == 0 {
		return 0, 0, true, fmt.Errorf("%w: WAL frame with page zero", ErrInvalidWAL)
	}
	sum.add(frame[:8])
	sum.add(frame[walFrameHeaderBytes:])
	if !sum.matches(frame[16:24]) {
		return 0, 0, true, fmt.Errorf("%w at %d", errWALFrameChecksum, offset)
	}
	return page, binary.BigEndian.Uint32(frame[4:]), true, nil
}
