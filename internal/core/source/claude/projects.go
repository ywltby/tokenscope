package claude

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/bits"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

// MappingState distinguishes an absent account map from a disabled or broken
// one. These states are part of the persisted parsing context revision.
type MappingState string

const (
	MappingDisabled MappingState = "disabled"
	MappingLoaded   MappingState = "loaded"
	MappingMissing  MappingState = "missing"
	MappingUnusable MappingState = "unusable"
)

// ProjectMapping is a frozen forward index for one explicitly bound root.
// Nil and zero-value mappings are disabled.
type ProjectMapping struct {
	bySlug    map[string]string
	revision  string
	state     MappingState
	conflicts []string
}

var disabledMapping = newMapping(MappingDisabled, nil, nil)

func DisabledMapping() *ProjectMapping { return disabledMapping }

func (m *ProjectMapping) State() MappingState {
	if m == nil || m.state == "" {
		return MappingDisabled
	}
	return m.state
}

func (m *ProjectMapping) Revision() string {
	if m == nil || m.revision == "" {
		return disabledMapping.revision
	}
	return m.revision
}

func (m *ProjectMapping) Entries() int {
	if m == nil {
		return 0
	}
	return len(m.bySlug)
}

func (m *ProjectMapping) Conflicts() []string {
	if m == nil {
		return nil
	}
	return slices.Clone(m.conflicts)
}

func (m *ProjectMapping) Resolve(slug string) (string, bool) {
	if m == nil {
		return "", false
	}
	id, ok := m.bySlug[slug]
	return id, ok
}

// LoadProjectMapping opens only the configured mapping path, as supplied by
// an already resolved source plan. It never falls back to a user's home.
func LoadProjectMapping(path string) *ProjectMapping {
	f, err := os.Open(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return newMapping(MappingMissing, nil, nil)
	case err != nil:
		return newMapping(MappingUnusable, nil, nil)
	}
	defer f.Close()
	return ParseProjectMapping(f)
}

// ParseProjectMapping reads one account index, including when supplied a
// protected acceptance input. Account maps require UTF-8 unlike lossy logs.
func ParseProjectMapping(r io.Reader) *ProjectMapping {
	raw, err := io.ReadAll(r)
	if err != nil || !utf8.Valid(raw) {
		return newMapping(MappingUnusable, nil, nil)
	}
	value, ok := serdeValue(raw)
	if !ok {
		return newMapping(MappingUnusable, nil, nil)
	}
	document, _ := value.(map[string]any)
	configured, ok := document["projects"].(map[string]any)
	if !ok {
		return newMapping(MappingUnusable, nil, nil)
	}
	bySlug := make(map[string]string)
	collisions := make(map[string]bool)
	var conflicts []string
	for path := range configured {
		id, ok := projectpath.Normalize(path)
		if !ok {
			continue
		}
		slug := SlugForPath(path)
		if collisions[slug] {
			continue
		}
		if prior, exists := bySlug[slug]; exists && prior != id {
			delete(bySlug, slug)
			collisions[slug] = true
			conflicts = append(conflicts, slug)
		} else {
			bySlug[slug] = id
		}
	}
	sort.Strings(conflicts)
	return newMapping(MappingLoaded, bySlug, conflicts)
}

type mappingFingerprint struct {
	present     bool
	size, nanos int64
}

type cacheEntry struct {
	fingerprint mappingFingerprint
	mapping     *ProjectMapping
}

var mappingCache = struct {
	sync.Mutex
	entries map[string]cacheEntry
}{entries: make(map[string]cacheEntry)}

// LoadCachedProjectMapping reuses successful and missing results only for
// the same size and nanosecond mtime, preserving the legacy refresh rules.
func LoadCachedProjectMapping(path string) *ProjectMapping {
	fingerprint := mappingFileFingerprint(path)
	mappingCache.Lock()
	if hit, ok := mappingCache.entries[path]; ok && hit.fingerprint == fingerprint {
		mappingCache.Unlock()
		return hit.mapping
	}
	mappingCache.Unlock()
	mapping := LoadProjectMapping(path)
	if mapping.State() != MappingUnusable {
		mappingCache.Lock()
		mappingCache.entries[path] = cacheEntry{fingerprint, mapping}
		mappingCache.Unlock()
	}
	return mapping
}

func mappingFileFingerprint(path string) mappingFingerprint {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return mappingFingerprint{}
	}
	mtime := info.ModTime()
	if mtime.Before(time.Unix(0, 0)) || mtime.After(time.Unix(0, math.MaxInt64)) {
		return mappingFingerprint{}
	}
	return mappingFingerprint{present: true, size: info.Size(), nanos: mtime.UnixNano()}
}

// SlugForPath matches Claude Code's byte-preserving ASCII letters and digits,
// using one '-' for every other Unicode scalar in the original spelling.
func SlugForPath(raw string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '-'
	}, raw)
}

func newMapping(state MappingState, bySlug map[string]string, conflicts []string) *ProjectMapping {
	keys := make([]string, 0, len(bySlug))
	for key := range bySlug {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	// Rust DefaultHasher::new() is fixed-key SipHash-1-3. Rust str::hash
	// feeds each UTF-8 value followed by 0xff rather than a length prefix.
	material := append([]byte(state), 0xff)
	for _, key := range keys {
		material = append(material, key...)
		material = append(material, 0xff)
		material = append(material, bySlug[key]...)
		material = append(material, 0xff)
	}
	revision := fmt.Sprintf("%s-%016x", state, mappingDigest(material))
	return &ProjectMapping{bySlug: bySlug, revision: revision, state: state, conflicts: conflicts}
}

func mappingDigest(data []byte) uint64 {
	a, b := uint64(0x736f6d6570736575), uint64(0x646f72616e646f6d)
	c, d := uint64(0x6c7967656e657261), uint64(0x7465646279746573)
	round := func() {
		a += b
		b = bits.RotateLeft64(b, 13) ^ a
		a = bits.RotateLeft64(a, 32)
		c += d
		d = bits.RotateLeft64(d, 16) ^ c
		a += d
		d = bits.RotateLeft64(d, 21) ^ a
		c += b
		b = bits.RotateLeft64(b, 17) ^ c
		c = bits.RotateLeft64(c, 32)
	}
	tail := uint64(len(data)&0xff) << 56
	for len(data) >= 8 {
		word := binary.LittleEndian.Uint64(data)
		d ^= word
		round()
		a ^= word
		data = data[8:]
	}
	for i, b := range data {
		tail |= uint64(b) << (8 * i)
	}
	d ^= tail
	round()
	a ^= tail
	c ^= 0xff
	round()
	round()
	round()
	return a ^ b ^ c ^ d
}
