package settings

import (
	"bytes"

	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math/bits"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/klauspost/compress/snappy"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

const (
	legacyLevelDBLogBlock = 32768
	legacyLevelDBLogHead  = 7
	legacyLevelDBMaxSeq   = 1<<56 - 1
	legacyLevelDBFooter   = 48
	legacyLevelDBMagic    = 0xdb4775248b80fb57
)

var legacyLevelDBCRC = crc32.MakeTable(crc32.Castagnoli)

// The first-party Chromium StorageKey has no trailing slash. Chromium
// stores an ASCII DOM Storage key with the Latin-1 format marker (0x01).
const legacyLocalStoragePrefix = "_http://tauri.localhost\x00\x01"

type legacyLevelDBSnapshot interface {
	names() ([]string, error)
	open(string) (*os.File, error)
	close()
}

type legacyManifestTable struct {
	level uint64
	num   uint64
}

type legacyLevelDBManifest struct {
	log, previous uint64
	seenLog       bool
	seenNext      bool
	seenSequence  bool
	tables        map[legacyManifestTable]uint64
}

type legacyLevelDBFiles struct {
	tables []legacyLevelDBTableFile
	logs   []string
}

type legacyLevelDBTableFile struct {
	name string
	size uint64
}

type legacyLevelDBValue struct {
	sequence uint64
	deleted  bool
	value    []byte
}

// readLegacyLocalStorage replays the authoritative on-disk version and WALs
// without opening a LevelDB instance, creating LOCK, or modifying the source.
// A genuinely absent directory is not corruption. An existing directory whose
// database is incomplete, unavailable or changing is instead an error.
func readLegacyLocalStorage(dir string) (map[string]string, error) {
	snap, err := openLegacyLevelDBSnapshot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer snap.close()
	if err := acceptance.RecordPath("legacy_prefs_open", dir, map[string]any{"entry": "CURRENT"}); err != nil {
		return nil, err
	}

	current, err := snap.open("CURRENT")
	if err != nil {
		return nil, fmt.Errorf("open legacy CURRENT: %w", err)
	}
	name, err := legacyManifestName(current)
	if err != nil {
		return nil, err
	}
	descriptor, err := snap.open(name)
	if err != nil {
		return nil, fmt.Errorf("open legacy descriptor: %w", err)
	}
	state, err := legacyReadManifest(descriptor)
	if err != nil {
		return nil, fmt.Errorf("read legacy descriptor: %w", err)
	}
	names, err := snap.names()
	if err != nil {
		return nil, err
	}
	active, err := state.files(names)
	if err != nil {
		return nil, err
	}

	// All participants are opened read-only, denying write and delete, before
	// any data is recovered. Retain their verified handles through the final
	// directory check. This also rejects a live writer on any selected file.
	var tables, logs []*os.File
	for _, entry := range active.tables {
		f, err := snap.open(entry.name)
		if err != nil {
			return nil, fmt.Errorf("open active legacy table: %w", err)
		}
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if info.Size() < 0 || uint64(info.Size()) != entry.size {
			return nil, errors.New("legacy table size disagrees with descriptor")
		}
		tables = append(tables, f)
	}
	for _, entry := range active.logs {
		f, err := snap.open(entry)
		if err != nil {
			return nil, fmt.Errorf("open active legacy WAL: %w", err)
		}
		logs = append(logs, f)
	}

	latest := make(map[string]legacyLevelDBValue, 4)
	visit := func(rawKey, value []byte, sequence uint64, deleted bool) error {
		if !bytes.HasPrefix(rawKey, []byte(legacyLocalStoragePrefix)) {
			return nil
		}
		key := string(rawKey[len(legacyLocalStoragePrefix):])
		switch key {
		case "tokenscope-theme", "tokenscope-token-colors", "tokenscope-view-filters", "tokenscope-tz":
		default:
			return nil
		}
		if prior, ok := latest[key]; ok {
			if sequence < prior.sequence {
				return nil
			}
			if sequence == prior.sequence {
				if deleted != prior.deleted || !bytes.Equal(value, prior.value) {
					return errors.New("contradictory legacy observations at the same sequence")
				}
				return nil
			}
		}
		latest[key] = legacyLevelDBValue{sequence, deleted, bytes.Clone(value)}
		return nil
	}
	for i, file := range tables {
		if err := legacyReadTable(file, active.tables[i].size, visit); err != nil {
			return nil, fmt.Errorf("recover legacy table %s: %w", active.tables[i].name, err)
		}
	}
	for i, file := range logs {
		if err := legacyReadLog(file, func(record []byte) error {
			return legacyWriteBatch(record, visit)
		}); err != nil {
			return nil, fmt.Errorf("recover legacy WAL %s: %w", active.logs[i], err)
		}
	}
	recheck, err := snap.names()
	if err != nil {
		return nil, err
	}
	now, err := state.files(recheck)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(now.tables, active.tables) || !slices.Equal(now.logs, active.logs) {
		return nil, errors.New("legacy LevelDB file set changed while reading")
	}

	out := make(map[string]string, len(latest))
	for key, record := range latest {
		if !record.deleted {
			value, err := legacyStorageString(record.value)
			if err != nil {
				return nil, err
			}
			out[key] = value
		}
	}
	return out, nil
}

func legacyManifestName(current io.Reader) (string, error) {
	const prefix = "MANIFEST-"
	raw, err := io.ReadAll(io.LimitReader(current, int64(len(prefix)+20+2)))
	if err != nil {
		return "", err
	}
	name, ok := strings.CutSuffix(string(raw), "\n")
	n, numeric := legacyDecimalNumber(strings.TrimPrefix(name, prefix))
	if !ok || !strings.HasPrefix(name, prefix) || !numeric || n == 0 {
		return "", errors.New("invalid legacy CURRENT descriptor name")
	}
	return name, nil
}

func legacyDecimalNumber(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

func (m legacyLevelDBManifest) files(names []string) (legacyLevelDBFiles, error) {
	var files legacyLevelDBFiles
	present := make(map[string]bool, len(names))
	type wal struct {
		num  uint64
		name string
	}
	var logs []wal
	for _, name := range names {
		present[name] = true
		decimal, ok := strings.CutSuffix(name, ".log")
		if !ok {
			continue
		}
		num, ok := legacyDecimalNumber(decimal)
		if ok && num != 0 && (num >= m.log || num == m.previous) {
			logs = append(logs, wal{num, name})
		}
	}
	sort.Slice(logs, func(i, j int) bool { return logs[i].num < logs[j].num })
	for i, log := range logs {
		if i > 0 && logs[i-1].num == log.num {
			return legacyLevelDBFiles{}, errors.New("duplicate legacy WAL file number")
		}
		files.logs = append(files.logs, log.name)
	}
	seen := make(map[uint64]bool, len(m.tables))
	for table, size := range m.tables {
		if seen[table.num] {
			return legacyLevelDBFiles{}, errors.New("duplicate active legacy table number")
		}
		seen[table.num] = true
		name := fmt.Sprintf("%06d.ldb", table.num)
		if !present[name] {
			name = fmt.Sprintf("%06d.sst", table.num)
		}
		if !present[name] {
			return legacyLevelDBFiles{}, errors.New("active legacy table is absent")
		}
		files.tables = append(files.tables, legacyLevelDBTableFile{name, size})
	}
	sort.Slice(files.tables, func(i, j int) bool { return files.tables[i].name < files.tables[j].name })
	return files, nil
}

func legacyReadManifest(in io.Reader) (legacyLevelDBManifest, error) {
	state := legacyLevelDBManifest{tables: make(map[legacyManifestTable]uint64)}
	err := legacyReadLog(in, func(raw []byte) error {
		buf := legacyLevelDBCursor{bytes: raw}
		add := make(map[legacyManifestTable]uint64)
		var remove []legacyManifestTable
		for len(buf.bytes) > 0 {
			switch buf.number() {
			case 1: // comparator
				if !bytes.Equal(buf.blob(), []byte("leveldb.BytewiseComparator")) {
					return errors.New("unsupported legacy LevelDB comparator")
				}
			case 2: // log number
				state.log, state.seenLog = buf.number(), true
			case 3: // next file number
				state.seenNext = buf.number() != 0
			case 4: // last sequence
				state.seenSequence = buf.number() <= legacyLevelDBMaxSeq
			case 5: // compaction pointer
				if buf.number() > 6 || len(buf.blob()) < 8 {
					return errors.New("invalid legacy compaction pointer")
				}
			case 6: // obsolete table
				table := legacyManifestTable{buf.number(), buf.number()}
				if table.level > 6 || table.num == 0 {
					return errors.New("invalid obsolete legacy table identity")
				}
				remove = append(remove, table)
			case 7: // active table
				table := legacyManifestTable{buf.number(), buf.number()}
				size := buf.number()
				first, last := buf.blob(), buf.blob()
				if table.level > 6 || table.num == 0 || size < legacyLevelDBFooter ||
					len(first) < 8 || len(last) < 8 {
					return errors.New("invalid active legacy table descriptor")
				}
				add[table] = size
			case 9: // previous log number
				state.previous = buf.number()
			default:
				return errors.New("unknown legacy manifest edit tag")
			}
			if buf.err != nil {
				return buf.err
			}
		}
		for _, table := range remove {
			delete(state.tables, table)
		}
		for table, size := range add {
			state.tables[table] = size
		}
		return nil
	})
	if err != nil {
		return legacyLevelDBManifest{}, err
	}
	if !state.seenNext || !state.seenLog || !state.seenSequence {
		return legacyLevelDBManifest{}, errors.New("legacy descriptor is incomplete")
	}
	return state, nil
}

type legacyLevelDBCursor struct {
	bytes []byte
	err   error
}

func (c *legacyLevelDBCursor) number() uint64 {
	if c.err != nil {
		return 0
	}
	n, width := binary.Uvarint(c.bytes)
	if width <= 0 {
		c.err = errors.New("invalid legacy LevelDB varint")
		return 0
	}
	c.bytes = c.bytes[width:]
	return n
}

func (c *legacyLevelDBCursor) take(n uint64) []byte {
	if c.err != nil {
		return nil
	}
	if n > uint64(len(c.bytes)) {
		c.err = errors.New("truncated legacy LevelDB field")
		return nil
	}
	result := c.bytes[:int(n)]
	c.bytes = c.bytes[int(n):]
	return result
}

func (c *legacyLevelDBCursor) blob() []byte { return c.take(c.number()) }

func legacyChecksum(a, b []byte) uint32 {
	return bits.RotateLeft32(crc32.Update(crc32.Checksum(a, legacyLevelDBCRC), legacyLevelDBCRC, b), -15) + 0xa282ead8
}

// legacyReadLog scans the common LevelDB physical log format used both in
// the MANIFEST and in write-ahead logs. A torn record is not treated as EOF.
func legacyReadLog(r io.Reader, record func([]byte) error) error {
	block := make([]byte, legacyLevelDBLogBlock)
	var fragments []byte
	assembling := false
	for {
		n, err := io.ReadFull(r, block)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		chunk := block[:n]
		for len(chunk) >= legacyLevelDBLogHead {
			checksum := binary.LittleEndian.Uint32(chunk)
			size := int(binary.LittleEndian.Uint16(chunk[4:]))
			kind := chunk[6]
			if kind == 0 && size == 0 && checksum == 0 && legacyAllZero(chunk) {
				break
			}
			if size > len(chunk)-legacyLevelDBLogHead {
				return errors.New("truncated legacy LevelDB physical record")
			}
			payload := chunk[legacyLevelDBLogHead : legacyLevelDBLogHead+size]
			if checksum != legacyChecksum(chunk[6:7], payload) {
				return errors.New("legacy LevelDB log checksum mismatch")
			}
			chunk = chunk[legacyLevelDBLogHead+size:]
			switch kind {
			case 1: // FULL
				if assembling {
					return errors.New("interrupted legacy LevelDB logical record")
				}
				if err := record(payload); err != nil {
					return err
				}
			case 2: // FIRST
				if assembling {
					return errors.New("overlapping legacy LevelDB logical records")
				}
				fragments = append(fragments[:0], payload...)
				assembling = true
			case 3, 4: // MIDDLE, LAST
				if !assembling {
					return errors.New("unexpected legacy LevelDB record fragment")
				}
				fragments = append(fragments, payload...)
				if kind == 4 {
					if err := record(fragments); err != nil {
						return err
					}
					fragments = fragments[:0]
					assembling = false
				}
			default:
				return errors.New("unsupported legacy LevelDB physical record kind")
			}
		}
		if !legacyAllZero(chunk) {
			return errors.New("invalid legacy LevelDB log trailer")
		}
		if err != nil {
			if assembling {
				return errors.New("truncated legacy LevelDB logical record")
			}
			return nil
		}
	}
}

func legacyAllZero(p []byte) bool {
	for _, b := range p {
		if b != 0 {
			return false
		}
	}
	return true
}

type legacyLevelDBVisit func(key, val []byte, sequence uint64, deleted bool) error

func legacyWriteBatch(record []byte, visit legacyLevelDBVisit) error {
	if len(record) < 12 {
		return errors.New("short legacy WriteBatch")
	}
	start := binary.LittleEndian.Uint64(record)
	count := uint64(binary.LittleEndian.Uint32(record[8:]))
	if start > legacyLevelDBMaxSeq || (count != 0 && count-1 > legacyLevelDBMaxSeq-start) {
		return errors.New("legacy WriteBatch sequence overflow")
	}
	buf := legacyLevelDBCursor{bytes: record[12:]}
	for i := uint64(0); i < count; i++ {
		tag := buf.take(1)
		if len(tag) != 1 || tag[0] > 1 {
			return errors.New("invalid legacy WriteBatch entry")
		}
		key := buf.blob()
		var value []byte
		if tag[0] == 1 {
			value = buf.blob()
		}
		if buf.err != nil {
			return buf.err
		}
		if err := visit(key, value, start+i, tag[0] == 0); err != nil {
			return err
		}
	}
	if len(buf.bytes) != 0 {
		return errors.New("legacy WriteBatch entry count mismatch")
	}
	return nil
}

type legacyBlockHandle struct {
	offset uint64
	size   uint64
}

func legacyReadTable(r io.ReaderAt, size uint64, visit legacyLevelDBVisit) error {
	footer := make([]byte, legacyLevelDBFooter)
	limit := size - legacyLevelDBFooter
	if _, err := r.ReadAt(footer, int64(limit)); err != nil {
		return err
	}
	if binary.LittleEndian.Uint64(footer[40:]) != legacyLevelDBMagic {
		return errors.New("unexpected legacy table footer magic")
	}
	address := legacyLevelDBCursor{bytes: footer[:40]}
	meta := legacyBlockHandle{address.number(), address.number()}
	index := legacyBlockHandle{address.number(), address.number()}
	if address.err != nil || !legacyAllZero(address.bytes) {
		return errors.New("invalid legacy table footer handles")
	}
	if _, err := legacyReadBlock(r, limit, meta); err != nil {
		return fmt.Errorf("read legacy table metaindex: %w", err)
	}
	idx, err := legacyReadBlock(r, limit, index)
	if err != nil {
		return err
	}
	var nextOffset uint64
	return legacyBlockRows(idx, func(_, payload []byte) error {
		address := legacyLevelDBCursor{bytes: payload}
		handle := legacyBlockHandle{address.number(), address.number()}
		if address.err != nil || len(address.bytes) != 0 || handle.offset < nextOffset {
			return errors.New("invalid legacy table index handle")
		}
		block, err := legacyReadBlock(r, meta.offset, handle)
		if err != nil {
			return err
		}
		nextOffset = handle.offset + handle.size + 5
		return legacyBlockRows(block, func(key, value []byte) error {
			if len(key) < 8 {
				return errors.New("short legacy internal key")
			}
			seqTag := binary.LittleEndian.Uint64(key[len(key)-8:])
			kind := byte(seqTag)
			if kind > 1 || (kind == 0 && len(value) != 0) {
				return errors.New("invalid legacy internal key type")
			}
			return visit(key[:len(key)-8], value, seqTag>>8, kind == 0)
		})
	})
}

func legacyReadBlock(r io.ReaderAt, maxOffset uint64, block legacyBlockHandle) ([]byte, error) {
	const trailer = 5
	maxInt := uint64(^uint(0) >> 1)
	if block.offset > maxOffset || maxOffset-block.offset < trailer ||
		block.size > maxOffset-block.offset-trailer || block.size > maxInt-trailer {
		return nil, errors.New("legacy table block is outside its file extent")
	}
	wire := make([]byte, int(block.size)+trailer)
	if _, err := r.ReadAt(wire, int64(block.offset)); err != nil {
		return nil, err
	}
	data := wire[:len(wire)-trailer]
	codec := wire[len(wire)-trailer]
	if binary.LittleEndian.Uint32(wire[len(wire)-4:]) != legacyChecksum(data, []byte{codec}) {
		return nil, errors.New("legacy table block checksum mismatch")
	}
	switch codec {
	case 0:
		return data, nil
	case 1:
		decoded, err := snappy.DecodedLen(data)
		// The largest standard Snappy expansion encodes 64 copied bytes
		// with 3 bytes of input. This cheap bound rejects fake lengths
		// before the decoder allocates.
		if err != nil || uint64(decoded) > uint64(len(data))*64/3 {
			return nil, errors.New("invalid legacy Snappy block length")
		}
		return snappy.Decode(nil, data)
	default:
		return nil, errors.New("unsupported legacy table block compression")
	}
}

func legacyBlockRows(block []byte, row func(key, value []byte) error) error {
	if len(block) < 8 {
		return errors.New("short legacy table block")
	}
	restarts := uint64(binary.LittleEndian.Uint32(block[len(block)-4:]))
	if restarts == 0 || restarts > uint64(len(block)-4)/4 {
		return errors.New("invalid legacy table restart count")
	}
	limit := len(block) - 4 - int(restarts)*4
	offsets := block[limit : len(block)-4]
	if binary.LittleEndian.Uint32(offsets) != 0 {
		return errors.New("invalid first legacy table restart")
	}
	if limit == 0 && len(offsets) == 4 {
		return nil
	}
	buf := legacyLevelDBCursor{bytes: block[:limit]}
	var previous []byte
	for len(buf.bytes) > 0 {
		pos := uint64(limit - len(buf.bytes))
		shared, suffix, length := buf.number(), buf.number(), buf.number()
		if shared > uint64(len(previous)) {
			return errors.New("invalid legacy table key prefix")
		}
		if len(offsets) > 0 {
			restart := uint64(binary.LittleEndian.Uint32(offsets))
			if restart < pos || restart >= uint64(limit) || (restart == pos && shared != 0) {
				return errors.New("invalid legacy table restart offset")
			}
			if restart == pos {
				offsets = offsets[4:]
			}
		}
		key := append(previous[:int(shared)], buf.take(suffix)...)
		value := buf.take(length)
		if buf.err != nil {
			return buf.err
		}
		if err := row(key, value); err != nil {
			return err
		}
		previous = key
	}
	if len(offsets) != 0 {
		return errors.New("unused legacy table restart")
	}
	return nil
}

func legacyStorageString(value []byte) (string, error) {
	if len(value) == 0 {
		return "", errors.New("missing Chromium Local Storage string marker")
	}
	switch value[0] {
	case 1:
		text := make([]rune, len(value)-1)
		for i, b := range value[1:] {
			text[i] = rune(b)
		}
		return string(text), nil
	case 0:
		payload := value[1:]
		if len(payload)%2 != 0 {
			return "", errors.New("truncated Chromium Local Storage UTF-16 value")
		}
		words := make([]uint16, len(payload)/2)
		for i := range words {
			words[i] = binary.LittleEndian.Uint16(payload[2*i:])
		}
		return string(utf16.Decode(words)), nil
	default:
		return "", errors.New("unsupported Chromium Local Storage string marker")
	}
}
