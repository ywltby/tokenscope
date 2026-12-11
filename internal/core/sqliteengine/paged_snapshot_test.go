package sqliteengine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func TestPagedSnapshotMatchesLastCommittedImage(t *testing.T) {
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		t.Run(order.String(), func(t *testing.T) {
			main := snapshotFixtureMain()
			page1 := bytes.Clone(main[:fixturePage])
			binary.BigEndian.PutUint32(page1[60:], 93)
			wal := snapshotFixtureWAL(order)
			wal.frameBody(1, 0, page1)
			wal.frame(2, 0, 0x22)
			wal.frame(4, 5, 0x44)
			wal.frame(4, 0, 0xff) // a same-page update not yet committed
			wal.frame(2, 0, 0xff)
			shortTail := append(bytes.Clone(wal.bytes), 1, 2, 3)
			next := len(wal.bytes)
			wal.frame(3, 5, 0xee)
			wal.bytes[next+8] ^= 1 // old salt at the next frame after WAL reset
			for _, b := range [][]byte{shortTail, wal.bytes} {
				view, err := newPageView(t.Context(), bytes.NewReader(main), int64(len(main)), bytes.NewReader(b), int64(len(b)), nil)
				if err != nil {
					t.Fatal(err)
				}
				want := append(page1, bytes.Repeat([]byte{0x22}, fixturePage)...)
				want = append(want, make([]byte, fixturePage)...)
				want = append(want, bytes.Repeat([]byte{0x44}, fixturePage)...)
				want = append(want, make([]byte, fixturePage)...)
				want[18], want[19] = 1, 1
				got := make([]byte, view.size)
				if n, err := view.ReadAt(got, 0); n != len(want) || err != nil || !bytes.Equal(got, want) {
					t.Fatalf("paged image differs from expected commit: read=%d err=%v", n, err)
				}
				tail := make([]byte, 15)
				if n, err := view.ReadAt(tail, view.size-10); n != 10 || !errors.Is(err, io.EOF) || !bytes.Equal(tail[:n], want[len(want)-10:]) {
					t.Fatalf("partial read: n=%d err=%v", n, err)
				}
				one := make([]byte, 1)
				if _, err := view.ReadAt(one, 19); err != nil || one[0] != 1 {
					t.Fatalf("partial header: value=%v err=%v", one, err)
				}
			}
		})
	}
}

func TestPagedSnapshotRefusesCorruptionAndCancellation(t *testing.T) {
	main := snapshotFixtureMain()
	wal := snapshotFixtureWAL(binary.LittleEndian)
	wal.frame(2, 2, 0x22)
	good := bytes.Clone(wal.bytes)
	wal.bytes[len(wal.bytes)-1] ^= 1
	open := func(ctx context.Context, wal []byte) (*pageView, error) {
		return newPageView(ctx, bytes.NewReader(main), int64(len(main)), bytes.NewReader(wal), int64(len(wal)), nil)
	}
	if _, err := open(t.Context(), wal.bytes); !errors.Is(err, ErrInvalidWAL) {
		t.Fatalf("corrupted committed data accepted: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	view, err := open(ctx, good)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	if n, err := view.ReadAt(make([]byte, fixturePage), 0); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("reads did not stop after cancellation: n=%d err=%v", n, err)
	}
}

func TestPagedSnapshotStopsAtFirstInvalidFrameAfterCommit(t *testing.T) {
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		t.Run(order.String(), func(t *testing.T) {
			main := snapshotFixtureMain()
			wal := snapshotFixtureWAL(order)
			wal.frame(2, 2, 0x22)
			wal.frame(2, 0, 0x33) // valid, but not yet part of a commit
			tail := len(wal.bytes)
			wal.frame(2, 3, 0x44)
			wal.frame(2, 3, 0x55)   // never resume decoding after the invalid frame
			wal.bytes[tail+16] ^= 1 // invalid checksum with matching salts
			view, err := newPageView(t.Context(), bytes.NewReader(main), int64(len(main)), bytes.NewReader(wal.bytes), int64(len(wal.bytes)), nil)
			if err != nil {
				t.Fatal(err)
			}
			if view.size != int64(len(main)) {
				t.Fatalf("untrusted WAL changed the committed size: %d", view.size)
			}
			got := make([]byte, fixturePage)
			if n, err := view.ReadAt(got, fixturePage); n != len(got) || err != nil || !bytes.Equal(got, bytes.Repeat([]byte{0x22}, fixturePage)) {
				t.Fatalf("did not keep the last trusted commit: n=%d err=%v", n, err)
			}
		})
	}
}

func TestPagedSnapshotShrinksAtTheLastCommit(t *testing.T) {
	main := snapshotFixtureMain()
	wal := snapshotFixtureWAL(binary.LittleEndian)
	wal.frame(3, 3, 0x33)
	wal.frame(2, 2, 0x22)
	wal.frame(3, 0, 0xff)
	view, err := newPageView(t.Context(), bytes.NewReader(main), int64(len(main)), bytes.NewReader(wal.bytes), int64(len(wal.bytes)), nil)
	if err != nil || view.size != 2*fixturePage {
		t.Fatalf("last commit did not shrink the view: view=%+v err=%v", view, err)
	}
	if n, err := view.ReadAt(make([]byte, 1), 2*fixturePage); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("discarded tail page is reachable: n=%d err=%v", n, err)
	}
}
