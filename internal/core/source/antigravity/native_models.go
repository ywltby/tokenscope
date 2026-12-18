package antigravity

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

type NativeState string

const (
	NativeNoCandidates     NativeState = "no-candidates"
	NativeNoAuthorizedRoot NativeState = "no-authorized-root"
	NativeMissing          NativeState = "missing"
	NativeUnusable         NativeState = "unusable"
	NativeLoaded           NativeState = "loaded"
)

// NativeProjection is an immutable model projection of one authorized session.
// Conversation bytes are never part of the result or diagnostics.
type NativeProjection struct {
	State                       NativeState
	AuthorizedRoot              string
	Revision                    string
	Stats                       sqliteengine.CaptureStats
	models                      map[uint64]string
	sourceKey, transcriptDigest string
}

func (p NativeProjection) Model(step uint64) (string, bool) {
	name, ok := p.models[step]
	return name, ok
}

// Models returns an independent copy of the model evidence.
func (p NativeProjection) Models() map[uint64]string { return maps.Clone(p.models) }

func emptyNativeProjection(state NativeState) NativeProjection {
	return newNativeProjection(state, "", nil, sqliteengine.CaptureStats{})
}

func newNativeProjection(state NativeState, root string, models map[uint64]string, stats sqliteengine.CaptureStats) NativeProjection {
	hash := sha256.New()
	var n [8]byte
	writeModel := func(value string) {
		binary.BigEndian.PutUint64(n[:], uint64(len(value)))
		_, _ = hash.Write(n[:])
		_, _ = hash.Write([]byte(value))
	}
	writeModel(string(state))
	for _, step := range slices.Sorted(maps.Keys(models)) {
		binary.BigEndian.PutUint64(n[:], step)
		_, _ = hash.Write(n[:])
		writeModel(models[step])
	}
	return NativeProjection{
		State: state, AuthorizedRoot: root, Revision: hex.EncodeToString(hash.Sum(nil)), Stats: stats, models: models,
	}
}

type nativeCacheEntry struct {
	digest string
	steps  []uint64
	models map[uint64]string
}

var nativeCache = struct {
	sync.Mutex
	entries map[string]nativeCacheEntry
}{entries: make(map[string]nativeCacheEntry)}

const nativeSnapshotBytes = 64 * 1024 * 1024

// loadNative is called only after the adapter proved ownership of the
// transcript and separately authorized its profile. FreezeReadOnly verifies
// the profile/conversations relationship again with the protected handles.
func loadNative(profile, session string, steps []uint64, stats *sqliteengine.CaptureStats) NativeProjection {
	if len(steps) == 0 {
		return emptyNativeProjection(NativeNoCandidates)
	}
	if !filepath.IsAbs(profile) || filepath.Clean(profile) != profile ||
		session == "" || session == "." || session == ".." || strings.ContainsAny(session, ":/\\\x00") {
		return emptyNativeProjection(NativeNoAuthorizedRoot)
	}
	if stats == nil {
		stats = new(sqliteengine.CaptureStats)
	}
	// A busy non-WAL native member is classified as unusable, without a probe,
	// sleep, or follow-up attempt. Active WAL members use the OS-level read-only
	// WAL pin while keeping the authorized conversations directory boundary.
	frozen, err := sqliteengine.FreezeReadOnly(
		filepath.Join(profile, "conversations", session+".db"),
		nativeSnapshotBytes, sqliteengine.FreezeOptions{NativeParent: profile, Stats: stats, AllowLiveWAL: true},
	)
	if err != nil {
		state := NativeUnusable
		if errors.Is(err, fs.ErrNotExist) {
			state = NativeMissing
		}
		return newNativeProjection(state, profile, nil, *stats)
	}

	key, digest := frozen.Key(), frozen.Digest()
	nativeCache.Lock()
	entry, ok := nativeCache.entries[key]
	nativeCache.Unlock()
	if ok && entry.digest == digest && slices.Equal(entry.steps, steps) {
		// Cache hits still perform a fresh protected capture first.
		return newNativeProjection(NativeLoaded, profile, entry.models, *stats)
	}

	snapshot, err := frozen.Open()
	if err != nil {
		return newNativeProjection(NativeUnusable, profile, nil, *stats)
	}
	models, err := projectNativeModels(snapshot, steps)
	if errors.Join(err, snapshot.Close()) != nil {
		return newNativeProjection(NativeUnusable, profile, nil, *stats)
	}
	if len(steps) <= 512 {
		nativeCache.Lock()
		if len(nativeCache.entries) >= 128 {
			clear(nativeCache.entries)
		}
		nativeCache.entries[key] = nativeCacheEntry{digest: digest, steps: slices.Clone(steps), models: models}
		nativeCache.Unlock()
	}
	return newNativeProjection(NativeLoaded, profile, models, *stats)
}

func projectNativeModels(snapshot *sqliteengine.Snapshot, steps []uint64) (map[uint64]string, error) {
	const stepSQL = "SELECT metadata FROM steps WHERE idx=?1 AND step_type=15"
	const generationSQL = "SELECT data FROM gen_metadata WHERE idx=?1"
	models := make(map[uint64]string)
	// Both schema entries must pass the restricted prepare even when the
	// candidate set yields no usable step or no generation identifier.
	err := snapshot.WithStatement(stepSQL, func(step *sqlite3.Stmt) error {
		return snapshot.WithStatement(generationSQL, func(gen *sqlite3.Stmt) error {
			for _, wanted := range steps {
				if wanted > math.MaxInt64 {
					continue
				}
				id, ok, err := nativeSingleBlob(step, int64(wanted), nativeGenerationIndex)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
				name, ok, err := nativeSingleBlob(gen, id, nativeModelFromGeneration)
				if err != nil {
					return err
				}
				if ok {
					models[wanted] = name
				}
			}
			return nil
		})
	})
	return models, err
}

func nativeSingleBlob[T any](stmt *sqlite3.Stmt, index int64, decode func([]byte) (T, bool)) (value T, ok bool, err error) {
	if err := stmt.BindInt64(1, index); err != nil {
		return value, false, err
	}
	defer func() { err = errors.Join(err, stmt.Reset()) }()
	if !stmt.Step() {
		return value, false, stmt.Err()
	}
	if stmt.ColumnType(0) == sqlite3.BLOB {
		value, ok = decode(stmt.ColumnRawBlob(0))
		if err := stmt.Err(); err != nil {
			return value, false, err
		}
	}
	// Even byte-identical duplicate rows are ambiguous.
	if stmt.Step() {
		return value, false, nil
	}
	return value, ok, stmt.Err()
}

type nativeWireValue struct {
	wire    uint8
	integer uint64
	raw     []byte
}

func nativeVarint(input *[]byte) (uint64, bool) {
	value, consumed := binary.Uvarint(*input)
	if consumed <= 0 {
		return 0, false
	}
	*input = (*input)[consumed:]
	return value, true
}

func nativeWireKey(input *[]byte) (tag uint32, wire uint8, ok bool) {
	raw, ok := nativeVarint(input)
	if !ok || raw > math.MaxUint32 || raw>>3 == 0 {
		return 0, 0, false
	}
	return uint32(raw >> 3), uint8(raw & 7), true
}

func nativeWireTake(input *[]byte, length uint64) ([]byte, bool) {
	if length > uint64(len(*input)) {
		return nil, false
	}
	value := (*input)[:int(length)]
	*input = (*input)[int(length):]
	return value, true
}

func nativeWireRead(input *[]byte, tag uint32, wire uint8, depth int) (out nativeWireValue, ok bool) {
	out.wire = wire
	switch wire {
	case 0:
		out.integer, ok = nativeVarint(input)
	case 1:
		_, ok = nativeWireTake(input, 8)
	case 2:
		length, valid := nativeVarint(input)
		if valid {
			out.raw, ok = nativeWireTake(input, length)
		}
	case 3:
		if depth >= 16 {
			return out, false
		}
		for {
			child, nextWire, valid := nativeWireKey(input)
			if !valid {
				return out, false
			}
			if nextWire == 4 {
				return out, tag == child
			}
			if _, valid := nativeWireRead(input, child, nextWire, depth+1); !valid {
				return out, false
			}
		}
	case 5:
		_, ok = nativeWireTake(input, 4)
	}
	return out, ok
}

func nativeWireField(input *[]byte) (uint32, nativeWireValue, bool) {
	tag, wire, ok := nativeWireKey(input)
	if !ok {
		return 0, nativeWireValue{}, false
	}
	value, ok := nativeWireRead(input, tag, wire, 0)
	return tag, value, ok
}

func nativeGenerationIndex(step []byte) (int64, bool) {
	var reference uint64
	var found bool
	for len(step) != 0 {
		tag, content, ok := nativeWireField(&step)
		if !ok {
			return 0, false
		}
		if tag != 20 {
			continue
		}
		if content.wire != 2 {
			return 0, false
		}
		var index uint64
		var indexFound bool
		for submessage := content.raw; len(submessage) != 0; {
			field, value, ok := nativeWireField(&submessage)
			if !ok {
				return 0, false
			}
			if field != 3 {
				continue
			}
			if value.wire != 0 || (indexFound && index != value.integer) {
				return 0, false
			}
			index, indexFound = value.integer, true
		}
		if index > math.MaxInt64 || (found && reference != index) {
			return 0, false
		}
		reference, found = index, true
	}
	return int64(reference), found
}

func nativeModelFromGeneration(generation []byte) (string, bool) {
	var choices [2]string
	var conflicts [2]bool
	for len(generation) != 0 {
		tag, content, ok := nativeWireField(&generation)
		if !ok {
			return "", false
		}
		if tag != 1 || content.wire != 2 {
			continue
		}
		for response := content.raw; len(response) != 0; {
			tag, choice, ok := nativeWireField(&response)
			if !ok {
				return "", false
			}
			var i int
			switch tag {
			case 21: // Tiered concrete model first.
				i = 0
			case 19:
				i = 1
			default:
				continue
			}
			if choice.wire != 2 || !utf8.Valid(choice.raw) {
				continue
			}
			trimmed := strings.TrimSpace(string(choice.raw))
			if len(trimmed) > 512 {
				continue
			}
			if kind, name := classifyModel(trimmed); kind == modelConcrete {
				if choices[i] != "" && choices[i] != name {
					conflicts[i] = true
				}
				choices[i] = name
			}
		}
	}
	for i, name := range choices {
		if name != "" && !conflicts[i] {
			return name, true
		}
	}
	return "", false
}
