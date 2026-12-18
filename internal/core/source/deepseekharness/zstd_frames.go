package deepseekharness

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// frameEnd reads headers only. A short final frame must never reach the
// decompressor, even if it contains a complete record before its checksum.
func frameEnd(file io.ReaderAt, start, size int64) (end int64, skip bool, err error) {
	var prefix [zstd.HeaderMaxSize]byte
	n, err := file.ReadAt(prefix[:min(int64(len(prefix)), size-start)], start)
	if err != nil {
		return 0, false, err
	}
	var h zstd.Header
	if err := h.Decode(prefix[:n]); err != nil {
		return 0, false, err
	}
	pos := start + int64(h.HeaderSize)
	if h.Skippable {
		if int64(h.SkippableSize) > size-pos {
			return 0, true, io.ErrUnexpectedEOF
		}
		return pos + int64(h.SkippableSize), true, nil
	}
	for {
		if size-pos < 3 {
			return 0, false, io.ErrUnexpectedEOF
		}
		var block [3]byte
		if _, err := file.ReadAt(block[:], pos); err != nil {
			return 0, false, err
		}
		bits := uint32(block[0]) | uint32(block[1])<<8 | uint32(block[2])<<16
		length := int64(bits >> 3)
		if length > 128<<10 {
			return 0, false, errors.New("Zstd 数据块过大")
		}
		switch (bits >> 1) & 3 {
		case 1:
			length = 1 // RLE stores one byte irrespective of the expanded length.
		case 3:
			return 0, false, errors.New("Zstd 数据块类型无效")
		}
		pos += 3
		if length > size-pos {
			return 0, false, io.ErrUnexpectedEOF
		}
		pos += length
		if bits&1 != 0 {
			break
		}
	}
	if h.HasCheckSum {
		if size-pos < 4 {
			return 0, false, io.ErrUnexpectedEOF
		}
		pos += 4
	}
	return pos, false, nil
}

func (p *parser) read(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	reader := bufio.NewReader(nil)
	// A record can cross frame boundaries. Only LF commits a logical line.
	var fragment []byte
	consume := func(r io.Reader) error {
		reader.Reset(r)
		for {
			raw, err := reader.ReadBytes('\n')
			if err == io.EOF {
				fragment = append(fragment, raw...)
				return nil
			}
			if err != nil {
				return err
			}
			if len(fragment) > 0 {
				raw = append(fragment, raw...)
				fragment = nil
			}
			if err := p.line(bytes.TrimSpace(raw)); err != nil {
				return err
			}
		}
	}
	if strings.HasSuffix(p.path, ".zstd") {
		decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return err
		}
		defer decoder.Close()
		for start := int64(0); start < size; {
			end, skip, err := frameEnd(file, start, size)
			if errors.Is(err, io.ErrUnexpectedEOF) {
				p.out.PendingTail = true
				break
			}
			if err != nil {
				return err
			}
			if !skip {
				if err := decoder.Reset(io.NewSectionReader(file, start, end-start)); err != nil {
					return err
				}
				// A decoder/checksum failure rejects the entire file. Nothing has
				// escaped the parser, including data from earlier complete frames.
				if err := consume(decoder); err != nil {
					return err
				}
			}
			start = end
		}
	} else if err := consume(io.NewSectionReader(file, 0, size)); err != nil {
		return err
	}
	if len(fragment) > 0 {
		p.out.PendingTail = true
	}
	return nil
}
