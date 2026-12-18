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
	return replaySnapshotWALPinned(db, wal, maxBytes, nil)
}

func replaySnapshotWALPinned(db, wal []byte, maxBytes int64, pin *walPin) ([]byte, error) {
	if int64(len(db)) > maxBytes {
		return nil, &SnapshotLimitError{Actual: uint64(len(db)), Limit: uint64(maxBytes)}
	}
	pageSize := snapshotPageSize(db)
	if pageSize == 0 {
		return nil, fmt.Errorf("%w: main database page format", ErrInvalidSnapshot)
	}
	if pin != nil {
		if err := verifyPinnedWALBytes(db, wal, pin); err != nil {
			return nil, err
		}
		if pin.mxFrame == 0 {
			if pin.nPage > 0 {
				db = db[:int64(pin.nPage)*int64(pageSize)]
			}
			return db, nil
		}
		walLimit, _ := pin.walBytes(int64(pageSize))
		wal = wal[:walLimit]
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
	if pin != nil && !bytes.Equal(salt, pin.salt[:]) {
		return nil, errWALPinMismatch
	}
	frameSize := walFrameHeaderBytes + pageSize
	var commitOffset, commitSize int
	var committedPages uint32
	for offset := walHeaderBytes; offset <= len(wal)-frameSize; offset += frameSize {
		frame := wal[offset : offset+frameSize]
		_, pages, current, err := validateWALFrame(&sum, salt, frame, int64(offset))
		if err != nil {
			if pin != nil {
				return nil, errWALPinMismatch
			}
			return nil, err
		}
		if !current {
			if pin != nil {
				return nil, errWALPinMismatch
			}
			break
		}
		if pages != 0 {
			size := int64(pages) * int64(pageSize)
			if size > maxBytes {
				return nil, &SnapshotLimitError{Actual: uint64(size), Limit: uint64(maxBytes)}
			}
			commitOffset, commitSize, committedPages = offset+frameSize, int(size), pages
		}
	}
	if pin != nil {
		if commitOffset != len(wal) || sum.left != pin.frameCksum[0] || sum.right != pin.frameCksum[1] {
			return nil, errWALPinMismatch
		}
		if pin.nPage > 0 && committedPages != pin.nPage {
			return nil, errWALPinMismatch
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

func verifyPinnedWALBytes(db, wal []byte, pin *walPin) error {
	pageSize := snapshotPageSize(db)
	if pageSize == 0 {
		return fmt.Errorf("%w: main database page format", ErrInvalidSnapshot)
	}
	if pin.mxFrame == 0 {
		if pin.nPage > 0 && int64(pin.nPage)*int64(pageSize) > int64(len(db)) {
			return errWALPinMismatch
		}
		return nil
	}
	walLimit, ok := pin.walBytes(int64(pageSize))
	if !ok || int64(len(wal)) < walLimit {
		return errWALPinMismatch
	}
	wal = wal[:walLimit]
	sum, err := validateWALHeader(wal[:walHeaderBytes], pageSize)
	if err != nil {
		return errWALPinMismatch
	}
	if !bytes.Equal(wal[16:24], pin.salt[:]) {
		return errWALPinMismatch
	}
	frameSize := walFrameHeaderBytes + pageSize
	var committedPages uint32
	var commitOffset int
	for offset := walHeaderBytes; offset <= len(wal)-frameSize; offset += frameSize {
		_, pages, current, err := validateWALFrame(&sum, pin.salt[:], wal[offset:offset+frameSize], int64(offset))
		if err != nil || !current {
			return errWALPinMismatch
		}
		if pages != 0 {
			commitOffset, committedPages = offset+frameSize, pages
		}
	}
	if commitOffset != len(wal) || sum.left != pin.frameCksum[0] || sum.right != pin.frameCksum[1] {
		return errWALPinMismatch
	}
	if pin.nPage > 0 && committedPages != pin.nPage {
		return errWALPinMismatch
	}
	return nil
}
