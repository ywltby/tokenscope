package sqliteengine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

const fixturePage = 512

func snapshotFixtureMain() []byte {
	data := make([]byte, 2*fixturePage)
	copy(data, "SQLite format 3\x00")
	binary.BigEndian.PutUint16(data[16:], fixturePage)
	data[18], data[19] = 2, 2
	copy(data[fixturePage:], bytes.Repeat([]byte{0x11}, fixturePage))
	return data
}

type snapshotWALFixture struct {
	bytes, covered []byte
	order          binary.ByteOrder
}

func snapshotFixtureWAL(order binary.ByteOrder) *snapshotWALFixture {
	magic := uint32(0x377f0682)
	if order == binary.BigEndian {
		magic++
	}
	w := &snapshotWALFixture{order: order}
	for _, n := range []uint32{magic, 3_007_000, fixturePage, 0, 0x10111213, 0x20212223} {
		w.covered = binary.BigEndian.AppendUint32(w.covered, n)
	}
	w.bytes = append(bytes.Clone(w.covered), w.checksum()...)
	return w
}

func (w *snapshotWALFixture) checksum() []byte {
	// Independently fold every checksum word in the fixture, instead of a
	// streaming per-frame checksum that could share a parser indexing bug.
	var left, right uint32
	for offset := 0; offset < len(w.covered); offset += 4 {
		word := w.order.Uint32(w.covered[offset:])
		if offset%8 == 0 {
			left += word + right
		} else {
			right += word + left
		}
	}
	return binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, left), right)
}

func (w *snapshotWALFixture) frame(page, commitPages uint32, fill byte) {
	w.frameBody(page, commitPages, bytes.Repeat([]byte{fill}, fixturePage))
}

func (w *snapshotWALFixture) frameBody(page, commitPages uint32, body []byte) {
	first := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, page), commitPages)
	w.covered = append(w.covered, first...)
	w.covered = append(w.covered, body...)
	w.bytes = append(w.bytes, first...)
	w.bytes = append(w.bytes, w.bytes[16:24]...)
	w.bytes = append(w.bytes, w.checksum()...)
	w.bytes = append(w.bytes, body...)
}

func TestReplaySnapshotWALCommitsAndObsoleteGeneration(t *testing.T) {
	for _, endian := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian} {
		t.Run(endian.String(), func(t *testing.T) {
			wal := snapshotFixtureWAL(endian)
			wal.frame(2, 2, 0x22)
			wal.frame(2, 0, 0x33)
			shortTail := append(bytes.Clone(wal.bytes), 1, 2, 3)
			offset := len(wal.bytes)
			wal.frame(2, 2, 0x44)
			wal.bytes[offset+8] ^= 1 // replace the salt on an obsolete generation
			wal.bytes[offset+16] ^= 1
			for _, encoded := range [][]byte{shortTail, wal.bytes} {
				data, err := replaySnapshotWAL(snapshotFixtureMain(), encoded, 8192)
				if err != nil || !bytes.Equal(data[fixturePage:], bytes.Repeat([]byte{0x22}, fixturePage)) {
					t.Fatalf("used an uncommitted/obsolete frame: %v", err)
				}
			}
		})
	}
}

func TestReplaySnapshotWALValidatesCompleteHeaderAndCurrentGeneration(t *testing.T) {
	wal := snapshotFixtureWAL(binary.LittleEndian)
	header := bytes.Clone(wal.bytes)
	for _, raw := range [][]byte{nil, header[:31], header} {
		main := snapshotFixtureMain()
		if got, err := replaySnapshotWAL(main, raw, int64(len(main))); err != nil || !bytes.Equal(got, main) {
			t.Fatalf("header-only WAL changed main: %v", err)
		}
	}
	badHeader := bytes.Clone(header)
	badHeader[24] ^= 1
	wal.frame(2, 2, 0x22)
	wal.frame(2, 0, 0x33)
	wal.bytes[len(wal.bytes)-1] ^= 1
	zero := snapshotFixtureWAL(binary.LittleEndian)
	zero.frame(0, 2, 0x44)
	for _, raw := range [][]byte{badHeader, wal.bytes, zero.bytes} {
		if _, err := replaySnapshotWAL(snapshotFixtureMain(), raw, 8192); !errors.Is(err, ErrInvalidSnapshot) {
			t.Fatalf("bad complete current WAL silently produced stale data: %v", err)
		}
	}
}

func TestReplaySnapshotWALSeparatelyCapsExpandedImage(t *testing.T) {
	wal := snapshotFixtureWAL(binary.LittleEndian)
	wal.frame(3, 20, 0x33)
	if _, err := replaySnapshotWAL(snapshotFixtureMain(), wal.bytes, 8192); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("expanded image limit: %v", err)
	}
	wal = snapshotFixtureWAL(binary.LittleEndian)
	wal.frame(3, 3, 0x33)
	got, err := replaySnapshotWAL(snapshotFixtureMain(), wal.bytes, 8192)
	if err != nil || len(got) != 3*fixturePage || got[2*fixturePage] != 0x33 {
		t.Fatalf("grow: size=%d err=%v", len(got), err)
	}
	wal.frame(2, 2, 0x22)
	got, err = replaySnapshotWAL(snapshotFixtureMain(), wal.bytes, 8192)
	if err != nil || len(got) != 2*fixturePage || got[fixturePage] != 0x22 {
		t.Fatalf("shrink: size=%d err=%v", len(got), err)
	}
}
