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

func TestPagedSnapshotDiscardsSameSaltChecksumTailWithoutCommit(t *testing.T) {
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		t.Run(order.String(), func(t *testing.T) {
			main := snapshotFixtureMain()
			page1 := bytes.Clone(main[:fixturePage])
			binary.BigEndian.PutUint32(page1[60:], 93)
			wal := snapshotFixtureWAL(order)
			wal.frameBody(1, 0, page1)
			wal.frame(2, 0, 0x22)
			tail := len(wal.bytes)
			wal.frame(3, 0, 0x33)
			wal.frame(2, 4, 0x44)   // checksum-valid if scanning incorrectly resumes
			wal.bytes[tail+16] ^= 1 // only corrupt the stored checksum, not its salt
			want := bytes.Clone(main)
			want[18], want[19] = 1, 1
			open := func(wal []byte) (*pageView, error) {
				return newPageView(t.Context(), bytes.NewReader(main), int64(len(main)), bytes.NewReader(wal), int64(len(wal)), nil)
			}
			oldSalt := bytes.Clone(wal.bytes)
			oldSalt[tail+8] ^= 1
			for name, raw := range map[string][]byte{
				"missing": nil, "partial_header": wal.bytes[:31], "header_only": wal.bytes[:32],
				"partial_frame": wal.bytes[:tail+walFrameHeaderBytes+1], "obsolete_salt": oldSalt,
				"same_salt_checksum": wal.bytes,
			} {
				t.Run(name, func(t *testing.T) {
					view, err := open(raw)
					if err != nil {
						t.Fatal(err)
					}
					if view.size != int64(len(want)) || len(view.frames) != 0 {
						t.Fatalf("uncommitted frames changed view size or page map: %+v", view)
					}
					got := make([]byte, view.size)
					if n, err := view.ReadAt(got, 0); n != len(want) || err != nil || !bytes.Equal(got, want) {
						t.Fatalf("uncommitted page data visible: read=%d err=%v", n, err)
					}
				})
			}
			if _, err := replaySnapshotWAL(bytes.Clone(main), wal.bytes, int64(len(main))); !errors.Is(err, ErrInvalidWAL) {
				t.Fatalf("whole-snapshot replay must still reject a corrupt frame: %v", err)
			}
			zeroPage := snapshotFixtureWAL(order)
			zeroPage.frameBody(1, 0, page1)
			zeroPage.frame(2, 0, 0x22)
			zeroPage.frame(0, 0, 0x33) // structurally invalid despite a valid checksum
			if _, err := open(zeroPage.bytes); !errors.Is(err, ErrInvalidWAL) {
				t.Fatalf("zero page after an uncommitted prefix must still be rejected: %v", err)
			}
			for _, i := range []int{0, 4, 8, 24} { // magic, version, page size, checksum
				badHeader := bytes.Clone(wal.bytes)
				badHeader[i] ^= 1
				if _, err := open(badHeader); !errors.Is(err, ErrInvalidWAL) {
					t.Fatalf("invalid WAL header at byte %d produced a view: %v", i, err)
				}
			}
			for _, badMain := range [][]byte{make([]byte, len(main)), main[:len(main)-1]} {
				if _, err := newPageView(t.Context(), bytes.NewReader(badMain), int64(len(badMain)), bytes.NewReader(wal.bytes), int64(len(wal.bytes)), nil); !errors.Is(err, ErrInvalidSnapshot) || errors.Is(err, ErrInvalidWAL) {
					t.Fatalf("not a checked main image: %v", err)
				}
			}
		})
	}
}

type testWALReadAt func([]byte, int64) (int, error)

func (f testWALReadAt) ReadAt(dst []byte, offset int64) (int, error) { return f(dst, offset) }

func TestPagedSnapshotPreservesWALReadFailureAndCancellation(t *testing.T) {
	main := snapshotFixtureMain()
	wal := snapshotFixtureWAL(binary.LittleEndian)
	wal.frame(1, 0, 0x11)
	wal.frame(2, 0, 0x22)
	prefetch := len(wal.bytes)
	wal.bytes[prefetch-1] ^= 1 // a complete checksum failure at the end of bytes already returned
	wal.frame(2, 2, 0x33)
	readErr := errors.New("protected WAL read failed")
	for _, tc := range []struct {
		name   string
		prefix int
	}{
		{"partway_through_frame", prefetch - 1},
		{"buffered_past_checksum_failure", prefetch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortFile := bytes.NewReader(wal.bytes[:tc.prefix])
			for _, underlyingErr := range []error{io.EOF, readErr} {
				read := testWALReadAt(func(p []byte, offset int64) (int, error) {
					n, err := shortFile.ReadAt(p, offset)
					if err != nil {
						return n, underlyingErr
					}
					return n, nil
				})
				if view, err := newPageView(t.Context(), bytes.NewReader(main), int64(len(main)), read, int64(len(wal.bytes)), nil); view != nil ||
					!(errors.Is(err, underlyingErr) || underlyingErr == io.EOF && errors.Is(err, io.ErrUnexpectedEOF)) {
					t.Fatalf("known-length WAL physical read error was ignored: want %v, view=%+v err=%v", underlyingErr, view, err)
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	read := testWALReadAt(func(p []byte, offset int64) (int, error) {
		n, err := bytes.NewReader(wal.bytes[:prefetch]).ReadAt(p, offset)
		cancel()
		return n, err
	})
	if view, err := newPageView(ctx, bytes.NewReader(main), int64(len(main)), read, int64(prefetch), nil); view != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("WAL index cancellation was ignored: view=%+v err=%v", view, err)
	}
}

func brokenFirstWAL(main []byte, order binary.ByteOrder) *snapshotWALFixture {
	page1 := bytes.Clone(main[:fixturePage])
	binary.BigEndian.PutUint32(page1[60:], 93)
	wal := snapshotFixtureWAL(order)
	wal.frameBody(1, 0, page1)
	wal.bytes[walHeaderBytes+16] ^= 1
	return wal
}

func TestPagedSnapshotAuditsBrokenFirstFrameBeforeUsingMain(t *testing.T) {
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		t.Run(order.String(), func(t *testing.T) {
			main := snapshotFixtureMain()
			want := bytes.Clone(main)
			want[18], want[19] = 1, 1
			wal := brokenFirstWAL(main, order)
			firstOnly := bytes.Clone(wal.bytes)
			second := len(wal.bytes)
			wal.frame(2, 0, 0x22)
			prefix := bytes.Clone(wal.bytes)
			commitOffset := len(wal.bytes)
			wal.frame(3, 3, 0x33)
			withMarker := bytes.Clone(wal.bytes)
			badMarker := bytes.Clone(withMarker)
			badMarker[commitOffset+16] ^= 1
			staleBoundary := bytes.Clone(withMarker)
			staleBoundary[commitOffset+8] ^= 1
			// The audit must not restart at a same-salt marker after the
			// first complete frame from an obsolete generation.
			wal.frame(2, 3, 0x44)
			staleBoundary = append(staleBoundary, wal.bytes[len(withMarker):]...)
			badFirstCommit := bytes.Clone(prefix)
			binary.BigEndian.PutUint32(badFirstCommit[walHeaderBytes+4:], 2)
			zeroPage := bytes.Clone(prefix)
			binary.BigEndian.PutUint32(zeroPage[second:], 0)
			for _, tc := range []struct {
				name     string
				raw      []byte
				wantMain bool
			}{
				{"only_bad_first", firstOnly, true},
				{"current_no_commit", prefix, true},
				{"truncated_commit_marker", withMarker[:len(withMarker)-1], true},
				{"stale_salt_ends_audit", staleBoundary, true},
				{"bad_first_claims_commit", badFirstCommit, false},
				{"later_claims_commit", withMarker, false},
				{"later_bad_checksum_claims_commit", badMarker, false},
				{"later_zero_page", zeroPage, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					stats := &CaptureStats{}
					view, err := newPageView(t.Context(), bytes.NewReader(main), int64(len(main)), bytes.NewReader(tc.raw), int64(len(tc.raw)), stats)
					if !tc.wantMain {
						if view != nil || !errors.Is(err, ErrInvalidWAL) {
							t.Fatalf("ambiguous WAL produced a snapshot: view=%+v err=%v", view, err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if len(view.frames) != 0 || view.size != int64(len(want)) || stats.PeakBytes > walPageReadBuffer+fixturePage+walFrameHeaderBytes {
						t.Fatalf("broken chain affected view or buffer budget: view=%+v stats=%+v", view, stats)
					}
					got := make([]byte, view.size)
					if n, err := view.ReadAt(got, 0); n != len(want) || err != nil || !bytes.Equal(got, want) {
						t.Fatalf("broken WAL altered the checked main: read=%d err=%v", n, err)
					}
				})
			}
			if _, err := replaySnapshotWAL(bytes.Clone(main), prefix, int64(len(main))); !errors.Is(err, ErrInvalidWAL) {
				t.Fatalf("whole-snapshot replay stopped rejecting the same corrupt WAL: %v", err)
			}
		})
	}
}

func TestPagedSnapshotBrokenFirstFrameAuditPreservesLateReadErrors(t *testing.T) {
	main := snapshotFixtureMain()
	wal := brokenFirstWAL(main, binary.LittleEndian)
	frame := bytes.Clone(wal.bytes[walHeaderBytes:])
	for len(wal.bytes) < walPageReadBuffer+2*len(frame) {
		wal.bytes = append(wal.bytes, frame...)
	}
	input := bytes.NewReader(wal.bytes)
	failure := errors.New("later pinned WAL read failed")
	for _, want := range []error{io.ErrUnexpectedEOF, failure, context.Canceled} {
		t.Run(want.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			read := testWALReadAt(func(p []byte, offset int64) (int, error) {
				if offset > 0 {
					switch want {
					case context.Canceled:
						cancel()
					case io.ErrUnexpectedEOF:
						return 0, nil // short read despite the pinned length
					default:
						return 0, failure
					}
				}
				return input.ReadAt(p, offset)
			})
			if view, err := newPageView(ctx, bytes.NewReader(main), int64(len(main)), read, int64(len(wal.bytes)), nil); view != nil || !errors.Is(err, want) {
				t.Fatalf("audit failure was replaced by a result or a format error: view=%+v err=%v", view, err)
			}
		})
	}
}
