package sqliteengine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestParseWalIndexHdrFromRealSQLiteWAL(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	path := filepath.Join(dir, "live.db")
	db, err := OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, body TEXT); INSERT INTO items VALUES (1, 'alpha'), (2, 'beta');`); err != nil {
		t.Fatal(err)
	}
	shmFile, err := os.Open(path + "-shm")
	if err != nil {
		t.Fatal(err)
	}
	defer shmFile.Close()
	var shmRaw [walSHMInfoBytes]byte
	if _, err := io.ReadFull(shmFile, shmRaw[:]); err != nil {
		t.Fatal(err)
	}
	info, err := parseWalSHMInfo(shmRaw[:])
	if err != nil {
		t.Fatalf("parseWalSHMInfo failed on real SQLite -shm: %v", err)
	}
	if info.hdr.pageSize != 4096 || info.hdr.mxFrame == 0 || info.hdr.nPage < 2 {
		t.Fatalf("unexpected real WalIndexHdr: %+v", info.hdr)
	}
	walRaw, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if len(walRaw) < walHeaderBytes || !bytes.Equal(info.hdr.salt[:], walRaw[16:24]) {
		t.Fatalf("shm salt %x != wal header salt %x", info.hdr.salt, walRaw[16:24])
	}
	sum, err := validateWALHeader(walRaw[:walHeaderBytes], int(info.hdr.pageSize))
	if err != nil {
		t.Fatal(err)
	}
	frameSize := walFrameHeaderBytes + int(info.hdr.pageSize)
	for frameIdx := uint32(0); frameIdx < info.hdr.mxFrame; frameIdx++ {
		off := walHeaderBytes + int(frameIdx)*frameSize
		_, _, current, err := validateWALFrame(&sum, info.hdr.salt[:], walRaw[off:off+frameSize], int64(off))
		if err != nil || !current {
			t.Fatalf("frame %d validation failed: current=%t err=%v", frameIdx+1, current, err)
		}
	}
	if sum.left != info.hdr.frameCksum[0] || sum.right != info.hdr.frameCksum[1] {
		t.Fatalf("frame checksum mismatch: computed=(%#x,%#x) shm=(%#x,%#x)",
			sum.left, sum.right, info.hdr.frameCksum[0], info.hdr.frameCksum[1])
	}
	if slot := info.pickReadSlot(); slot < 1 || slot > 4 {
		t.Fatalf("invalid read lock slot: %d", slot)
	}
}

func TestParseWalIndexHdrRejectsInvalidAndMidCommit(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	path := filepath.Join(dir, "live.db")
	db, err := OpenReadWrite(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(x INTEGER); INSERT INTO t VALUES (1);`); err != nil {
		t.Fatal(err)
	}
	shmFile, err := os.Open(path + "-shm")
	if err != nil {
		t.Fatal(err)
	}
	defer shmFile.Close()
	var valid [walSHMInfoBytes]byte
	if _, err := io.ReadFull(shmFile, valid[:]); err != nil {
		t.Fatal(err)
	}

	if _, err := parseWalSHMInfo(valid[:walSHMInfoBytes-1]); !errors.Is(err, ErrInvalidWAL) {
		t.Fatalf("short shm accepted: %v", err)
	}

	midCommit := valid
	midCommit[16] ^= 1 // hdr1 differs from hdr2 while writer commits
	if _, err := parseWalSHMInfo(midCommit[:]); !errors.Is(err, errSHMRetryable) {
		t.Fatalf("hdr1!=hdr2 should be retryable, got: %v", err)
	}

	uninit := valid
	uninit[12] = 0
	uninit[48+12] = 0
	if _, err := parseWalSHMInfo(uninit[:]); !errors.Is(err, errSHMRetryable) {
		t.Fatalf("isInit==0 should be retryable, got: %v", err)
	}

	badCksum := valid
	badCksum[40] ^= 0xff
	badCksum[48+40] ^= 0xff
	if _, err := parseWalSHMInfo(badCksum[:]); !errors.Is(err, ErrInvalidWAL) {
		t.Fatalf("corrupted hdr checksum accepted: %v", err)
	}

	badVer := valid
	badVer[0] ^= 1
	badVer[48] ^= 1
	if _, err := parseWalSHMInfo(badVer[:]); !errors.Is(err, ErrInvalidWAL) {
		t.Fatalf("invalid iVersion accepted: %v", err)
	}

	// Slot selection prefers an existing slot matching mxFrame, else slot 4.
	info, err := parseWalSHMInfo(valid[:])
	if err != nil {
		t.Fatal(err)
	}
	info.readMarks = [5]uint32{0, 0xffffffff, info.hdr.mxFrame, 0xffffffff, 0xffffffff}
	if got := info.pickReadSlot(); got != 2 {
		t.Fatalf("pickReadSlot = %d, want 2", got)
	}
	info.readMarks = [5]uint32{0, 0xffffffff, 0xffffffff, 0xffffffff, 0xffffffff}
	if got := info.pickReadSlot(); got != 4 {
		t.Fatalf("pickReadSlot = %d, want 4", got)
	}
}

type boundedReaderAt struct {
	r     io.ReaderAt
	limit int64
	t     *testing.T
}

func (b boundedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > b.limit {
		b.t.Fatalf("read crossed pinned WAL limit %d: off=%d len=%d", b.limit, off, len(p))
	}
	return b.r.ReadAt(p, off)
}

func TestPinnedWALStopsStrictlyAtMxFrameAndVerifiesChecksum(t *testing.T) {
	main := snapshotFixtureMain()
	wal := snapshotFixtureWAL(binary.LittleEndian)
	wal.frame(2, 2, 0x22)
	wal.frame(3, 3, 0x33)
	pinnedLimit := int64(len(wal.bytes))
	var salt [8]byte
	copy(salt[:], wal.bytes[16:24])
	lastFrameStart := len(wal.bytes) - (walFrameHeaderBytes + fixturePage)
	pin := &walPin{
		mxFrame: 2,
		nPage:   3,
		salt:    salt,
		frameCksum: [2]uint32{
			binary.BigEndian.Uint32(wal.bytes[lastFrameStart+16 : lastFrameStart+20]),
			binary.BigEndian.Uint32(wal.bytes[lastFrameStart+20 : lastFrameStart+24]),
		},
	}
	// Append another committed frame plus trailing garbage beyond mxFrame.
	wal.frame(2, 4, 0x99)
	wal.bytes = append(wal.bytes, 0xde, 0xad, 0xbe, 0xef)

	guarded := boundedReaderAt{r: bytes.NewReader(wal.bytes), limit: pinnedLimit, t: t}
	view, err := newPageViewWithPin(t.Context(), bytes.NewReader(main), int64(len(main)), guarded, int64(len(wal.bytes)), pin, nil)
	if err != nil {
		t.Fatalf("newPageViewWithPin failed: %v", err)
	}
	if view.size != 3*fixturePage {
		t.Fatalf("pinned view.size = %d, want %d", view.size, 3*fixturePage)
	}
	page2 := make([]byte, fixturePage)
	if _, err := view.ReadAt(page2, fixturePage); err != nil || !bytes.Equal(page2, bytes.Repeat([]byte{0x22}, fixturePage)) {
		t.Fatalf("pinned view leaked uncommitted/future frame into page 2: err=%v", err)
	}

	// Same verification for replaySnapshotWALPinned.
	img, err := replaySnapshotWALPinned(bytes.Clone(main), wal.bytes[:pinnedLimit], 16<<20, pin)
	if err != nil {
		t.Fatalf("replaySnapshotWALPinned failed: %v", err)
	}
	if len(img) != 3*fixturePage || !bytes.Equal(img[fixturePage:2*fixturePage], bytes.Repeat([]byte{0x22}, fixturePage)) {
		t.Fatalf("replayed pinned image mismatch: len=%d", len(img))
	}

	// Mismatched salt or frame checksum must be rejected as retryable pin mismatch.
	badSalt := *pin
	badSalt.salt[0] ^= 1
	if _, err := newPageViewWithPin(t.Context(), bytes.NewReader(main), int64(len(main)), bytes.NewReader(wal.bytes), int64(len(wal.bytes)), &badSalt, nil); !errors.Is(err, errWALPinMismatch) {
		t.Fatalf("mismatched pin salt got %v, want errWALPinMismatch", err)
	}
	badCksum := *pin
	badCksum.frameCksum[0] ^= 1
	if _, err := newPageViewWithPin(t.Context(), bytes.NewReader(main), int64(len(main)), bytes.NewReader(wal.bytes), int64(len(wal.bytes)), &badCksum, nil); !errors.Is(err, errWALPinMismatch) {
		t.Fatalf("mismatched pin checksum got %v, want errWALPinMismatch", err)
	}

	// mxFrame == 0 ignores stale WAL completely and pins size to nPage.
	zeroPin := &walPin{mxFrame: 0, nPage: 2}
	zeroGuard := boundedReaderAt{r: bytes.NewReader(wal.bytes), limit: 0, t: t}
	zeroView, err := newPageViewWithPin(t.Context(), bytes.NewReader(main), int64(len(main)), zeroGuard, int64(len(wal.bytes)), zeroPin, nil)
	if err != nil || zeroView.size != 2*fixturePage {
		t.Fatalf("zero mxFrame pin failed: view=%+v err=%v", zeroView, err)
	}
}
