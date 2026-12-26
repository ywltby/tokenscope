package qoder

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

const (
	stateNonceSize  = 12
	stateTagSize    = 16
	masterKeySize   = 32
	maxRuntimeBytes = 256 << 20
	maxAnchorBytes  = 1 << 20
)

var byteArrayPattern = regexp.MustCompile(`(?:Buffer|Uint8Array)\.from\(\s*\[([0-9,\s]+)\]\s*\)`)

// KeyRing recovers candidate master keys lazily from the installed worker
// runtimes and keeps them for the duration of one collection only.
type KeyRing struct {
	mu             sync.Mutex
	acceptanceRoot string
	sources        []string
	next           int
	keys           []loadedKey
	loadErrs       []error
}

type loadedKey struct {
	key  []byte
	aead cipher.AEAD
}

// NewKeyRing prepares a lazy key ring for app. Explicit installRoots replace
// OS discovery; each root may be an installation directory, a resources
// directory, or a worker runtime file.
func NewKeyRing(app App, installRoots ...string) (*KeyRing, error) {
	if len(installRoots) == 0 {
		var err error
		installRoots, err = DefaultInstallRoots(app)
		if err != nil {
			return nil, err
		}
	} else if err := app.validate(); err != nil {
		return nil, err
	}
	return &KeyRing{sources: runtimeSources(installRoots)}, nil
}

// ExtractMasterKey recovers the 32-byte AES master key from a worker runtime
// file. The key value is never embedded in TokenScope: the session-state crypto
// module is located by its exported error names and the 32-byte byte literal
// declared alongside it supplies the key.
func ExtractMasterKey(data []byte) ([]byte, error) {
	candidates := byteArrayKeyCandidates(data)
	if len(candidates) == 0 {
		return nil, ErrMasterKeyUnavailable
	}
	if key := nearestKeyToAnchors(data, candidates, []string{
		"SessionStateDecryptionError",
		"SessionStateCryptoError",
	}); key != nil {
		return key, nil
	}
	if key := nearestKeyToAnchors(data, candidates, []string{"getMasterKey"}); key != nil {
		return key, nil
	}
	if len(candidates) == 1 {
		return append([]byte(nil), candidates[0].key...), nil
	}
	return nil, ErrMasterKeyUnavailable
}

type keyCandidate struct {
	start, end int
	key        []byte
}

func byteArrayKeyCandidates(data []byte) []keyCandidate {
	matches := byteArrayPattern.FindAllSubmatchIndex(data, -1)
	out := make([]keyCandidate, 0, len(matches))
	for _, m := range matches {
		key, ok := parseByteArray(data[m[2]:m[3]])
		if ok {
			out = append(out, keyCandidate{start: m[0], end: m[1], key: key})
		}
	}
	return out
}

func parseByteArray(raw []byte) ([]byte, bool) {
	parts := strings.Split(string(raw), ",")
	if len(parts) != masterKeySize {
		return nil, false
	}
	key := make([]byte, masterKeySize)
	for i, part := range parts {
		value, err := strconv.ParseUint(strings.TrimSpace(part), 10, 8)
		if err != nil {
			return nil, false
		}
		key[i] = byte(value)
	}
	return key, true
}

func nearestKeyToAnchors(data []byte, candidates []keyCandidate, anchors []string) []byte {
	var positions []int
	for _, anchor := range anchors {
		needle := []byte(anchor)
		for remaining := data; len(remaining) != 0; {
			i := bytes.Index(remaining, needle)
			if i < 0 {
				break
			}
			positions = append(positions, len(data)-len(remaining)+i)
			remaining = remaining[i+len(needle):]
		}
	}
	if len(positions) == 0 {
		return nil
	}
	best := -1
	bestDistance := maxAnchorBytes + 1
	for i, candidate := range candidates {
		for _, pos := range positions {
			distance := 0
			switch {
			case pos < candidate.start:
				distance = candidate.start - pos
			case pos > candidate.end:
				distance = pos - candidate.end
			}
			if distance < bestDistance {
				bestDistance = distance
				best = i
			}
		}
	}
	if best < 0 || bestDistance > maxAnchorBytes {
		return nil
	}
	return append([]byte(nil), candidates[best].key...)
}

func (r *KeyRing) open(ctx context.Context, nonce, ciphertext, tag, aad []byte) ([]byte, error) {
	if len(nonce) != stateNonceSize || len(tag) != stateTagSize {
		return nil, ErrMalformedState
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	var lastAuth error
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for i := range r.keys {
			plain, err := openGCM(r.keys[i].aead, nonce, ciphertext, tag, aad)
			if err == nil {
				return plain, nil
			}
			lastAuth = err
		}
		if r.next < len(r.sources) {
			source := r.sources[r.next]
			r.next++
			key, err := readMasterKey(ctx, source, r.acceptanceRoot)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				r.loadErrs = append(r.loadErrs, fmt.Errorf("%s: %w", source, err))
				continue
			}
			if hasLoadedKey(r.keys, key) {
				continue
			}
			block, err := aes.NewCipher(key)
			if err != nil {
				r.loadErrs = append(r.loadErrs, fmt.Errorf("%s: %w", source, err))
				continue
			}
			aead, err := cipher.NewGCM(block)
			if err != nil {
				r.loadErrs = append(r.loadErrs, fmt.Errorf("%s: %w", source, err))
				continue
			}
			r.keys = append(r.keys, loadedKey{key: key, aead: aead})
			continue
		}
		if len(r.keys) == 0 {
			if len(r.loadErrs) != 0 {
				return nil, fmt.Errorf("%w: %w", ErrMasterKeyUnavailable, errors.Join(r.loadErrs...))
			}
			return nil, ErrMasterKeyUnavailable
		}
		if lastAuth == nil {
			lastAuth = errors.New("认证标签不匹配")
		}
		return nil, fmt.Errorf("%w: %w", ErrDecryptionFailed, lastAuth)
	}
}

func openGCM(aead cipher.AEAD, nonce, ciphertext, tag, aad []byte) ([]byte, error) {
	sealed := make([]byte, 0, len(ciphertext)+len(tag))
	sealed = append(sealed, ciphertext...)
	sealed = append(sealed, tag...)
	return aead.Open(nil, nonce, sealed, aad)
}

func hasLoadedKey(keys []loadedKey, key []byte) bool {
	for i := range keys {
		if bytes.Equal(keys[i].key, key) {
			return true
		}
	}
	return false
}

func readMasterKey(ctx context.Context, path, acceptanceRoot string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := readBoundedFile(path, acceptanceRoot, maxRuntimeBytes)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := ExtractMasterKey(data)
	if err != nil {
		return nil, err
	}
	if len(key) != masterKeySize {
		return nil, ErrMasterKeyUnavailable
	}
	return key, nil
}

func readBoundedFile(path, acceptanceRoot string, limit int64) ([]byte, error) {
	info, err := fsutil.InspectNoFollow(path)
	if err != nil {
		return nil, err
	}
	if info.Reparse || info.IsDir {
		return nil, errors.New("不是普通文件")
	}
	if acceptanceRoot != "" && info.Links > 1 {
		return nil, errors.New("验收文件存在非独立链接")
	}
	if info.Size > uint64(limit) {
		return nil, fmt.Errorf("文件超过 %d 字节上限", limit)
	}
	file, err := source.OpenInput(path, acceptanceRoot)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("文件超过 %d 字节上限", limit)
	}
	return data, nil
}

func runtimeSources(roots []string) []string {
	return runtimeSourcesScoped(roots, "")
}

func runtimeSourcesScoped(roots []string, acceptanceRoot string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(path string) {
		path = filepath.Clean(path)
		key := path
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			key = strings.ToLower(path)
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, path)
		}
	}
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if acceptanceRoot != "" {
			scoped, err := discovery.ScopedPath(root, acceptanceRoot)
			if err != nil {
				continue
			}
			root = scoped
		} else {
			root = filepath.Clean(root)
		}
		info, err := fsutil.InspectNoFollow(root)
		if err == nil && !info.Reparse && !info.IsDir {
			if strings.HasPrefix(strings.ToLower(filepath.Base(root)), "qoder-worker-runtime") {
				add(root)
			}
			continue
		}
		for _, resources := range installedResourcesDirs(root, acceptanceRoot) {
			for _, path := range workerRuntimeFiles(resources, acceptanceRoot) {
				add(path)
			}
		}
	}
	return out
}

func installedResourcesDirs(root, acceptanceRoot string) []string {
	root = filepath.Clean(root)
	if isScopedDir(filepath.Join(root, "app.asar.unpacked"), acceptanceRoot) || isScopedFile(filepath.Join(root, "app.asar"), acceptanceRoot) {
		return []string{root}
	}
	var out []string
	seen := make(map[string]bool)
	add := func(path string) {
		if path == "" {
			return
		}
		key := strings.ToLower(path)
		if !seen[key] {
			seen[key] = true
			out = append(out, path)
		}
	}
	versionsDir := filepath.Join(root, ".qoder-versions")
	if entries, err := readDirEntries(versionsDir, acceptanceRoot); err == nil {
		var versions []string
		for _, entry := range entries {
			if entry.IsDir() {
				versions = append(versions, entry.Name())
			}
		}
		sort.SliceStable(versions, func(i, j int) bool {
			return compareVersions(versions[i], versions[j]) > 0
		})
		for _, version := range versions {
			add(findResourcesDir(filepath.Join(versionsDir, version), acceptanceRoot))
		}
	}
	add(findResourcesDir(root, acceptanceRoot))
	return out
}

func findResourcesDir(parent, acceptanceRoot string) string {
	for _, name := range []string{"resources", "Resources"} {
		path := filepath.Join(parent, name)
		if isScopedDir(path, acceptanceRoot) {
			return path
		}
	}
	return ""
}

func workerRuntimeFiles(resources, acceptanceRoot string) []string {
	sdkRoot := filepath.Join(resources, "app.asar.unpacked", "node_modules", "@qoder-ai")
	entries, err := readDirEntries(sdkRoot, acceptanceRoot)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), "agent-sdk") {
			continue
		}
		workerDir := filepath.Join(sdkRoot, entry.Name(), "dist", "_worker")
		entrypoint := workerEntrypoint(workerDir, acceptanceRoot)
		if entrypoint == "" {
			continue
		}
		path := filepath.Join(workerDir, entrypoint)
		if isScopedFile(path, acceptanceRoot) {
			out = append(out, path)
		}
	}
	return out
}

func workerEntrypoint(workerDir, acceptanceRoot string) string {
	if data, err := readBoundedFile(filepath.Join(workerDir, "runtime-info.json"), acceptanceRoot, 4<<20); err == nil {
		var info struct {
			Entrypoint string `json:"entrypoint"`
		}
		if json.Unmarshal(data, &info) == nil && info.Entrypoint != "" &&
			filepath.Base(info.Entrypoint) == info.Entrypoint {
			if isScopedFile(filepath.Join(workerDir, info.Entrypoint), acceptanceRoot) {
				return info.Entrypoint
			}
		}
	}
	entries, err := readDirEntries(workerDir, acceptanceRoot)
	if err != nil {
		return ""
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(strings.ToLower(name), "qoder-worker-runtime") &&
			strings.HasSuffix(strings.ToLower(name), ".mjs") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) != 0 {
		return names[0]
	}
	return ""
}

func readDirEntries(path, acceptanceRoot string) ([]os.DirEntry, error) {
	if acceptanceRoot != "" {
		return discovery.ReadScopedDirectory(path, acceptanceRoot)
	}
	return os.ReadDir(path)
}

func isScopedDir(path, acceptanceRoot string) bool {
	if acceptanceRoot != "" {
		scoped, err := discovery.ScopedPath(path, acceptanceRoot)
		if err != nil {
			return false
		}
		path = scoped
	}
	info, err := fsutil.InspectNoFollow(path)
	return err == nil && !info.Reparse && info.IsDir
}

func isScopedFile(path, acceptanceRoot string) bool {
	if acceptanceRoot != "" {
		scoped, err := discovery.ScopedPath(path, acceptanceRoot)
		if err != nil {
			return false
		}
		path = scoped
	}
	info, err := fsutil.InspectNoFollow(path)
	return err == nil && !info.Reparse && !info.IsDir && (acceptanceRoot == "" || info.Links <= 1)
}

func compareVersions(left, right string) int {
	lparts := strings.Split(left, ".")
	rparts := strings.Split(right, ".")
	n := max(len(lparts), len(rparts))
	for i := range n {
		lv, rv := "0", "0"
		if i < len(lparts) {
			lv = lparts[i]
		}
		if i < len(rparts) {
			rv = rparts[i]
		}
		li, lerr := strconv.Atoi(lv)
		ri, rerr := strconv.Atoi(rv)
		switch {
		case lerr == nil && rerr == nil:
			if li != ri {
				if li < ri {
					return -1
				}
				return 1
			}
		default:
			if cmp := strings.Compare(lv, rv); cmp != 0 {
				return cmp
			}
		}
	}
	return strings.Compare(left, right)
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
