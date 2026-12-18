package sqliteengine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	walIndexHdrBytes = 48
	walCkptInfoBytes = 24 // nBackfill (4) + aReadMark[5] (20)
	// Strictly covers WalIndexHdr x2 (0..95) + nBackfill + aReadMark[0..4] (96..119),
	// stopping before SQLite's mandatory Windows lock byte range (120..135).
	walSHMInfoBytes = walIndexHdrBytes*2 + walCkptInfoBytes
)

var (
	errSHMRetryable   = errors.New("SQLite WAL-index header is mid-update")
	errWALPinMismatch = fmt.Errorf("%w: pinned WAL does not match WAL-index header", ErrInvalidWAL)
)

type walIndexHdr struct {
	version     uint32
	change      uint32
	bigEndCksum bool
	pageSize    uint32
	mxFrame     uint32
	nPage       uint32
	frameCksum  [2]uint32
	salt        [8]byte
}

type walSHMInfo struct {
	hdr       walIndexHdr
	nBackfill uint32
	readMarks [5]uint32
}

type walPin struct {
	mxFrame    uint32
	nPage      uint32
	salt       [8]byte
	frameCksum [2]uint32
}

func (h walIndexHdr) pin() walPin {
	return walPin{
		mxFrame:    h.mxFrame,
		nPage:      h.nPage,
		salt:       h.salt,
		frameCksum: h.frameCksum,
	}
}

func (p walPin) walBytes(pageSize int64) (int64, bool) {
	if p.mxFrame == 0 {
		return 0, true
	}
	frameSize := walFrameHeaderBytes + pageSize
	if frameSize <= 0 || int64(p.mxFrame) > (math.MaxInt64-walHeaderBytes)/frameSize {
		return 0, false
	}
	return walHeaderBytes + int64(p.mxFrame)*frameSize, true
}

func (info walSHMInfo) pickReadSlot() uint32 {
	for slot := uint32(1); slot <= 4; slot++ {
		if info.readMarks[slot] == info.hdr.mxFrame {
			return slot
		}
	}
	// SQLite allocates reader marks starting from slot 1 upward, so slot 4
	// has the lowest contention with concurrent readers.
	return 4
}

func parseWalSHMInfo(raw []byte) (walSHMInfo, error) {
	if len(raw) < walSHMInfoBytes {
		return walSHMInfo{}, fmt.Errorf("%w: truncated WAL-index header (%d bytes)", ErrInvalidWAL, len(raw))
	}
	hdr1 := raw[:walIndexHdrBytes]
	hdr2 := raw[walIndexHdrBytes : walIndexHdrBytes*2]
	if !bytes.Equal(hdr1, hdr2) {
		return walSHMInfo{}, errSHMRetryable
	}
	if hdr1[12] == 0 {
		return walSHMInfo{}, errSHMRetryable
	}
	if hdr1[12] != 1 || (hdr1[13] != 0 && hdr1[13] != 1) {
		return walSHMInfo{}, fmt.Errorf("%w: invalid WAL-index flags", ErrInvalidWAL)
	}
	order := binary.NativeEndian
	version := order.Uint32(hdr1[0:4])
	if version != walFormatVersion {
		return walSHMInfo{}, fmt.Errorf("%w: unsupported WAL-index version %d", ErrInvalidWAL, version)
	}
	var sum walChecksum
	sum.order = order
	sum.add(hdr1[:40])
	cksum0 := order.Uint32(hdr1[40:44])
	cksum1 := order.Uint32(hdr1[44:48])
	if sum.left != cksum0 || sum.right != cksum1 {
		return walSHMInfo{}, fmt.Errorf("%w: WAL-index header checksum mismatch", ErrInvalidWAL)
	}
	pageSize := uint32(order.Uint16(hdr1[14:16]))
	if pageSize == 1 {
		pageSize = 65536
	}
	if pageSize < 512 || pageSize > 65536 || pageSize&(pageSize-1) != 0 {
		return walSHMInfo{}, fmt.Errorf("%w: invalid WAL-index page size %d", ErrInvalidWAL, pageSize)
	}
	var info walSHMInfo
	info.hdr = walIndexHdr{
		version:     version,
		change:      order.Uint32(hdr1[8:12]),
		bigEndCksum: hdr1[13] != 0,
		pageSize:    pageSize,
		mxFrame:     order.Uint32(hdr1[16:20]),
		nPage:       order.Uint32(hdr1[20:24]),
		frameCksum:  [2]uint32{order.Uint32(hdr1[24:28]), order.Uint32(hdr1[28:32])},
	}
	copy(info.hdr.salt[:], hdr1[32:40])
	ckpt := raw[walIndexHdrBytes*2 : walSHMInfoBytes]
	info.nBackfill = order.Uint32(ckpt[0:4])
	for i := range info.readMarks {
		info.readMarks[i] = order.Uint32(ckpt[4+i*4 : 8+i*4])
	}
	return info, nil
}
