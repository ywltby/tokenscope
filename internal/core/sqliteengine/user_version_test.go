package sqliteengine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
)

type versionHeaderOnlyReader struct {
	t     *testing.T
	data  []byte
	reads int
}

func (r *versionHeaderOnlyReader) ReadAt(p []byte, offset int64) (int, error) {
	r.t.Helper()
	r.reads++
	if offset != 0 || len(p) != 100 {
		return 0, fmt.Errorf("read beyond SQLite header: offset %d length %d", offset, len(p))
	}
	return copy(p, r.data), nil
}

func TestFrozenUserVersionDoesNotReadLargeMainAndUsesOnlyCommittedPageOne(t *testing.T) {
	main := snapshotFixtureMain()
	binary.BigEndian.PutUint32(main[60:64], 6)
	header := &versionHeaderOnlyReader{t: t, data: main[:100]}
	const pretendLength = int64(1) << 40
	if version, err := userVersionFromFrozen(header, pretendLength, nil, 0); err != nil || version != 6 || header.reads != 1 {
		t.Fatalf("header-only check: version %d, reads %d, error %v", version, header.reads, err)
	}
	for _, order := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian} {
		t.Run(order.String(), func(t *testing.T) {
			wal := snapshotFixtureWAL(order)
			pageOne := bytes.Clone(main[:fixturePage])
			binary.BigEndian.PutUint32(pageOne[60:64], 99)
			wal.frameBody(1, 0, pageOne)
			wal.frame(2, 2, 0x55) // the commit frame is not Page 1
			binary.BigEndian.PutUint32(pageOne[60:64], 7)
			wal.frameBody(1, 0, pageOne) // a complete but uncommitted update
			withPartialTail := append(bytes.Clone(wal.bytes), 1, 2, 3)
			r := &versionHeaderOnlyReader{t: t, data: main[:100]}
			if v, err := userVersionFromFrozen(r, pretendLength, bytes.NewReader(withPartialTail), int64(len(withPartialTail))); err != nil || v != 99 || r.reads != 1 {
				t.Fatalf("committed Page 1: version %d, main reads %d, error %v", v, r.reads, err)
			}
			wal.bytes[len(wal.bytes)-1] ^= 1
			if _, err := userVersionFromFrozen(r, pretendLength, bytes.NewReader(wal.bytes), int64(len(wal.bytes))); !errors.Is(err, ErrInvalidSnapshot) {
				t.Fatalf("invalid complete WAL frame did not fail closed: %v", err)
			}
		})
	}
}
