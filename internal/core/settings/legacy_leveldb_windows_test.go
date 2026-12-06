//go:build windows

package settings

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"io/fs"
	"math/bits"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/klauspost/compress/snappy"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

const legacyTestFilters = `{"by":"project","agent":"codex","preset":null,"rollupsMode":"detail_only","drill":{"type":"project","key":"项目","label":"项目🧪"},"modelKeyVersion":1}`

func TestReadLegacyLocalStorageFollowsManifestAndWAL(t *testing.T) {
	dir := writeLegacyTestProfile(t, legacyTestProfile())
	before := fingerprintLegacyTestProfile(t, dir)

	got, err := readLegacyLocalStorage(dir)
	if err != nil {
		t.Fatalf("read synthetic Local Storage: %v", err)
	}
	want := map[string]string{
		"tokenscope-theme":        "dark",
		"tokenscope-view-filters": legacyTestFilters,
		"tokenscope-tz":           "UTC",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("authoritative preferences = %#v, want %#v", got, want)
	}
	assertLegacyTestProfileUnchanged(t, dir, before)
}

func TestReadLegacyLocalStorageReturnsLiveFourthPreference(t *testing.T) {
	files := legacyTestProfile()
	var wal legacyTestLog
	wal.add(legacyTestBatch(90, legacyTestDatum{
		key:   "_https://unrelated.invalid\x00\x01tokenscope-token-colors",
		value: "\xff",
	}))
	files["000012.log"] = wal.bytes
	dir := writeLegacyTestProfile(t, files)
	before := fingerprintLegacyTestProfile(t, dir)
	got, err := readLegacyLocalStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got["tokenscope-token-colors"] != `{"input":"#11AAFF"}` {
		t.Errorf("live four-key state = %#v", got)
	}
	assertLegacyTestProfileUnchanged(t, dir, before)
}

func TestReadLegacyLocalStorageDoesNotReportCorruptOrBusyAsEmpty(t *testing.T) {
	for _, tc := range []struct {
		name   string
		want   string
		damage func(map[string][]byte)
	}{
		{"escaping-CURRENT", "invalid legacy CURRENT", func(files map[string][]byte) {
			files["CURRENT"] = []byte("../MANIFEST-000010\n")
		}},
		{"missing-active-MANIFEST", "open legacy descriptor", func(files map[string][]byte) {
			delete(files, "MANIFEST-000010")
		}},
		{"missing-CURRENT-in-existing-directory", "open legacy CURRENT", func(files map[string][]byte) {
			delete(files, "CURRENT")
		}},
		{"corrupt-MANIFEST-CRC", "legacy LevelDB log checksum mismatch", func(files map[string][]byte) {
			files["MANIFEST-000010"][0] ^= 1
		}},
		{"missing-active-table", "active legacy table is absent", func(files map[string][]byte) {
			delete(files, "000003.ldb")
		}},
		{"corrupt-SST-data-CRC", "legacy table block checksum mismatch", func(files map[string][]byte) {
			files["000003.ldb"][2] ^= 1
		}},
		{"corrupt-selected-WAL-CRC", "legacy LevelDB log checksum mismatch", func(files map[string][]byte) {
			files["000012.log"][0] ^= 1
		}},
		{"truncated-selected-WAL", "truncated legacy LevelDB physical record", func(files map[string][]byte) {
			f := files["000011.log"]
			files["000011.log"] = f[:len(f)-2]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := legacyTestProfile()
			tc.damage(files)
			dir := writeLegacyTestProfile(t, files)
			before := fingerprintLegacyTestProfile(t, dir)
			got, err := readLegacyLocalStorage(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(got) != 0 {
				t.Errorf("inconsistent source = %#v, %v, want %q with no preferences", got, err, tc.want)
			}
			assertLegacyTestProfileUnchanged(t, dir, before)
		})
	}

	t.Run("writer-holds-selected-WAL", func(t *testing.T) {
		dir := writeLegacyTestProfile(t, legacyTestProfile())
		before := fingerprintLegacyTestProfile(t, dir)
		path, err := windows.UTF16PtrFromString(filepath.Join(dir, "000012.log"))
		if err != nil {
			t.Fatal(err)
		}
		holder, err := windows.CreateFile(path, windows.GENERIC_WRITE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if holder != windows.InvalidHandle {
				_ = windows.CloseHandle(holder)
			}
		})
		got, readErr := readLegacyLocalStorage(dir)
		err = windows.CloseHandle(holder)
		holder = windows.InvalidHandle
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(readErr, windows.STATUS_SHARING_VIOLATION) || len(got) != 0 {
			t.Errorf("busy source = %#v, %v, want sharing violation with no preferences", got, readErr)
		}
		assertLegacyTestProfileUnchanged(t, dir, before)
	})
}

func TestReadLegacyLocalStorageAbsentDirectoryDoesNotCreateSource(t *testing.T) {
	dir := writeLegacyTestProfile(t, nil)
	before := fingerprintLegacyTestProfile(t, dir)
	got, err := readLegacyLocalStorage(filepath.Join(dir, "absent"))
	if err != nil || len(got) != 0 {
		t.Errorf("absent source = %#v, %v, want no data and no error", got, err)
	}
	assertLegacyTestProfileUnchanged(t, dir, before)
}

func TestReadLegacyLocalStorageRefusesLinkedActiveFile(t *testing.T) {
	root := writeLegacyTestProfile(t, nil)
	profile := filepath.Join(root, "inside")
	if err := os.Mkdir(profile, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range legacyTestProfile() {
		path := filepath.Join(profile, name)
		if name == "000003.ldb" {
			hostWitness := filepath.Join(root, "outside-witness.ldb")
			if err := os.WriteFile(hostWitness, data, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(hostWitness, path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	before := fingerprintLegacyTestProfile(t, root)
	got, err := readLegacyLocalStorage(profile)
	if err == nil || !strings.Contains(err.Error(), "hard-linked") || len(got) != 0 {
		t.Errorf("hardlinked table = %#v, %v, want error with no preferences", got, err)
	}
	assertLegacyTestProfileUnchanged(t, root, before)
}

func TestLegacyLevelDBSnapshotPinsAncestorsAndRejectsRedirects(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	parent := filepath.Join(root, "parent")
	profile := filepath.Join(parent, "leveldb")
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range legacyTestProfile() {
		if err := os.WriteFile(filepath.Join(profile, name), value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	moved := filepath.Join(root, "moved")
	if err := os.Rename(parent, moved); err != nil {
		t.Fatalf("unheld ancestor did not move: %v", err)
	}
	if err := os.Rename(moved, parent); err != nil {
		t.Fatal(err)
	}
	if got, err := readLegacyLocalStorage(profile); err != nil || got["tokenscope-theme"] != "dark" {
		t.Fatalf("ordinary profile could not be read as a positive control: %#v, %v", got, err)
	}
	link := filepath.Join(root, "redirect")
	if err := os.Symlink(parent, link); err != nil {
		t.Fatal(err)
	}
	if got, err := readLegacyLocalStorage(filepath.Join(link, "leveldb")); err == nil || len(got) != 0 {
		t.Fatalf("redirected ancestor accepted: %#v, %v", got, err)
	}
	snapshot, err := openLegacyLevelDBSnapshot(profile)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.close()
	if err := os.Rename(parent, moved); err == nil {
		t.Fatal("a pinned legacy ancestor was replaced")
	}
}

func legacyTestProfile() map[string][]byte {
	appKey := func(name string) string { return "_http://tauri.localhost\x00\x01" + name }
	otherKey := func(name string) string { return "_http://tauri.localhost.unrelated.invalid\x00\x01" + name }
	latin := func(value string) string { return "\x01" + value }
	active := legacyTestTable([]legacyTestDatum{
		{"VERSION", "1", 1, false},
		{appKey("other"), latin("uncopied"), 19, false},
		{appKey("tokenscope-theme"), latin("system"), 10, false},
		{appKey("tokenscope-theme"), latin("light"), 12, false},
		{appKey("tokenscope-token-colors"), latin(`{"input":"#11AAFF"}`), 15, false},
		{appKey("tokenscope-tz"), latin("Asia/Shanghai"), 17, false},
		{appKey("tokenscope-view-filters"), legacyTestUTF16(legacyTestFilters), 18, false},
		{appKey("tokenscope-view-filters"), latin(`{"by":"day"}`), 11, false},
		{otherKey("tokenscope-view-filters"), "\xff", 69, false},
	})
	orphan := legacyTestTable([]legacyTestDatum{
		{appKey("tokenscope-theme"), latin("orphan"), 123, false},
		{appKey("tokenscope-token-colors"), latin(`{"input":"#000000"}`), 124, false},
		{appKey("tokenscope-tz"), latin("Asia/Tokyo"), 125, false},
	})
	newTable := func(file uint64, size int, firstKey, lastKey string, firstSequence, lastSequence uint64) []byte {
		p := []byte{7, 0}
		p = binary.AppendUvarint(p, file)
		p = binary.AppendUvarint(p, uint64(size))
		p = legacyTestBlob(p, legacyTestInternalKey(legacyTestDatum{key: firstKey, seq: firstSequence}))
		return legacyTestBlob(p, legacyTestInternalKey(legacyTestDatum{key: lastKey, seq: lastSequence}))
	}
	// VersionEdit comparator, log number, next-file, last-sequence and previous log.
	edit := legacyTestBlob([]byte{1}, []byte("leveldb.BytewiseComparator"))
	edit = append(edit, 2, 11, 3, 20, 4, 70, 9, 7)
	edit = append(edit, newTable(3, len(active), "VERSION", otherKey("tokenscope-view-filters"), 1, 69)...)
	edit = append(edit, newTable(4, len(orphan), appKey("tokenscope-theme"), appKey("tokenscope-tz"), 123, 125)...)
	var manifest legacyTestLog
	manifest.add(edit)
	manifest.add([]byte{6, 0, 4}) // Delete file 4 at level 0 without unlinking it.

	var oldWAL, prevWAL, minWAL, nextWAL legacyTestLog
	oldWAL.add(legacyTestBatch(999, legacyTestDatum{key: appKey("tokenscope-theme"), value: latin("ancient")}))
	prevWAL.add(legacyTestBatch(63, legacyTestDatum{key: appKey("tokenscope-tz"), value: latin("UTC")}))
	// Force a batch through FIRST/MIDDLE/LAST across three physical blocks.
	minWAL.add(legacyTestBatch(81,
		legacyTestDatum{key: otherKey("huge"), value: latin(strings.Repeat("q", 70000))},
		legacyTestDatum{key: appKey("tokenscope-theme"), value: latin("dark")},
	))
	// Recovery must replay a newer log even though the descriptor has not named it.
	nextWAL.add(legacyTestBatch(90,
		legacyTestDatum{key: appKey("tokenscope-token-colors"), deleted: true},
		legacyTestDatum{key: otherKey("tokenscope-theme"), value: "\xff"},
	))

	return map[string][]byte{
		"CURRENT":         []byte("MANIFEST-000010\n"),
		"MANIFEST-000010": manifest.bytes,
		"MANIFEST-000009": []byte("irrelevant previous manifest"),
		"000003.ldb":      active,
		"000004.ldb":      orphan,
		"000002.log":      oldWAL.bytes,
		"000007.log":      prevWAL.bytes,
		"000011.log":      minWAL.bytes,
		"000012.log":      nextWAL.bytes,
	}
}

type legacyTestDatum struct {
	key, value string
	seq        uint64
	deleted    bool
}

func legacyTestUTF16(value string) string {
	buf := []byte{0}
	for _, unit := range utf16.Encode([]rune(value)) {
		buf = binary.LittleEndian.AppendUint16(buf, unit)
	}
	return string(buf)
}

func legacyTestBlob(dst, value []byte) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(value))), value...)
}

type legacyTestLog struct{ bytes []byte }

func (l *legacyTestLog) add(record []byte) {
	first := true
	for first || len(record) != 0 {
		space := 32768 - len(l.bytes)%32768
		if space < 7 {
			l.bytes = append(l.bytes, make([]byte, space)...)
			space = 32768
		}
		n := min(len(record), space-7)
		last := n == len(record)
		var kind byte
		switch {
		case first && last:
			kind = 1
		case first:
			kind = 2
		case last:
			kind = 4
		default:
			kind = 3
		}
		payload := record[:n]
		sum := legacyTestChecksum([]byte{kind}, payload)
		l.bytes = binary.LittleEndian.AppendUint32(l.bytes, sum)
		l.bytes = binary.LittleEndian.AppendUint16(l.bytes, uint16(n))
		l.bytes = append(l.bytes, kind)
		l.bytes = append(l.bytes, payload...)
		record = record[n:]
		first = false
	}
}

func legacyTestChecksum(first, second []byte) uint32 {
	table := crc32.MakeTable(crc32.Castagnoli)
	checksum := crc32.Update(crc32.Checksum(first, table), table, second)
	return bits.RotateLeft32(checksum, -15) + 0xa282ead8
}

func legacyTestBatch(sequence uint64, rows ...legacyTestDatum) []byte {
	buf := binary.LittleEndian.AppendUint64(nil, sequence)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(rows)))
	for _, row := range rows {
		kind := byte(1)
		if row.deleted {
			kind = 0
		}
		buf = legacyTestBlob(append(buf, kind), []byte(row.key))
		if !row.deleted {
			buf = legacyTestBlob(buf, []byte(row.value))
		}
	}
	return buf
}

func legacyTestInternalKey(row legacyTestDatum) []byte {
	kind := uint64(1)
	if row.deleted {
		kind = 0
	}
	return binary.LittleEndian.AppendUint64([]byte(row.key), row.seq<<8|kind)
}

type legacyTestBlockRow struct{ key, value []byte }

func legacyTestTable(rows []legacyTestDatum) []byte {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].key != rows[j].key {
			return rows[i].key < rows[j].key
		}
		return rows[i].seq > rows[j].seq
	})
	var file []byte
	var indexes []legacyTestBlockRow
	for start := 0; start < len(rows); start += 4 {
		var entries []legacyTestBlockRow
		for _, row := range rows[start:min(start+4, len(rows))] {
			entries = append(entries, legacyTestBlockRow{legacyTestInternalKey(row), []byte(row.value)})
		}
		var handle []byte
		// Keep both raw and Snappy data blocks in the same active table.
		file, handle = legacyTestWriteBlock(file, legacyTestBlock(entries), (start/4)%2 == 1)
		indexes = append(indexes, legacyTestBlockRow{entries[len(entries)-1].key, handle})
	}
	var metaHandle, indexHandle []byte
	file, metaHandle = legacyTestWriteBlock(file, legacyTestBlock(nil), false)
	file, indexHandle = legacyTestWriteBlock(file, legacyTestBlock(indexes), false)
	footer := append(metaHandle, indexHandle...)
	footer = append(footer, make([]byte, 40-len(footer))...)
	footer = binary.LittleEndian.AppendUint64(footer, 0xdb4775248b80fb57)
	return append(file, footer...)
}

func legacyTestWriteBlock(file, data []byte, compress bool) ([]byte, []byte) {
	var codec byte
	if compress {
		codec = 1
		data = snappy.Encode(nil, data)
	}
	handle := binary.AppendUvarint(nil, uint64(len(file)))
	handle = binary.AppendUvarint(handle, uint64(len(data)))
	file = append(file, data...)
	file = append(file, codec)
	return binary.LittleEndian.AppendUint32(file, legacyTestChecksum(data, []byte{codec})), handle
}

func legacyTestBlock(rows []legacyTestBlockRow) []byte {
	var body, previous []byte
	restarts := []uint32{0}
	for i, row := range rows {
		prefix := 0
		if i%2 != 0 {
			for prefix < min(len(previous), len(row.key)) && previous[prefix] == row.key[prefix] {
				prefix++
			}
		} else if i != 0 {
			restarts = append(restarts, uint32(len(body)))
		}
		body = binary.AppendUvarint(body, uint64(prefix))
		body = binary.AppendUvarint(body, uint64(len(row.key)-prefix))
		body = binary.AppendUvarint(body, uint64(len(row.value)))
		body = append(body, row.key[prefix:]...)
		body = append(body, row.value...)
		previous = row.key
	}
	for _, restart := range restarts {
		body = binary.LittleEndian.AppendUint32(body, restart)
	}
	return binary.LittleEndian.AppendUint32(body, uint32(len(restarts)))
}

func writeLegacyTestProfile(t *testing.T, fixtures map[string][]byte) string {
	t.Helper()
	dir := testutil.RecycledTempDir(t)
	for name, data := range fixtures {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

type legacyTestFingerprint struct {
	mode fs.FileMode
	size int64
	time time.Time
	hash [32]byte
}

func fingerprintLegacyTestProfile(t *testing.T, dir string) map[string]legacyTestFingerprint {
	t.Helper()
	all := make(map[string]legacyTestFingerprint)
	err := filepath.WalkDir(dir, func(current string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		f, err := os.Open(current)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		path, err := filepath.Rel(dir, current)
		if err != nil {
			return err
		}
		item := legacyTestFingerprint{mode: info.Mode(), size: info.Size(), time: info.ModTime()}
		if info.Mode().IsRegular() {
			raw, err := io.ReadAll(f)
			if err != nil {
				return err
			}
			item.hash = sha256.Sum256(raw)
		}
		all[path] = item
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func assertLegacyTestProfileUnchanged(t *testing.T, dir string, before map[string]legacyTestFingerprint) {
	t.Helper()
	after := fingerprintLegacyTestProfile(t, dir)
	if reflect.DeepEqual(before, after) {
		return
	}
	paths := make(map[string]bool)
	for p := range before {
		paths[p] = true
	}
	for p := range after {
		paths[p] = true
	}
	for p := range paths {
		b, was := before[p]
		a, is := after[p]
		if was != is || b != a {
			t.Errorf("source path %q changed: before (present=%v %+v), after (present=%v %+v)", p, was, b, is, a)
		}
	}
}
