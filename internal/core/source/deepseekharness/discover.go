// Package deepseekharness reads DeepSeek Harness generation logs.
package deepseekharness

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

var errLayout = errors.New("DeepSeek Harness 会话路径不符合预期布局")

func generation(name string) (uint64, bool) {
	name = strings.TrimSuffix(name, ".zstd")
	stem, ok := strings.CutSuffix(name, ".jsonl")
	if !ok {
		return 0, false
	}
	if stem == "session" {
		return 0, true
	}
	suffix, ok := strings.CutPrefix(stem, "session.v")
	if !ok || len(suffix) == 0 || suffix[0] == '0' {
		return 0, false
	}
	v, err := strconv.ParseUint(suffix, 10, 53)
	return v, err == nil
}

// Open only direct children of the pinned handle. Reject redirected directories,
// including in-tree links which could lead to a different session.
func child(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
		return nil, errLayout
	}
	next, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := next.Stat(".")
	if err == nil && !os.SameFile(before, after) {
		err = errLayout
	}
	if err != nil {
		return nil, errors.Join(err, next.Close())
	}
	return next, nil
}

func sessions(path, scope string) (*os.Root, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errLayout
	}
	anchor := scope
	if anchor == "" {
		anchor = filepath.VolumeName(path) + string(filepath.Separator)
	}
	rel, err := filepath.Rel(anchor, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errLayout
	}
	var root *os.Root
	if scope != "" {
		guarded, release, err := discovery.OpenScopedRoot(anchor)
		if err != nil {
			return nil, err
		}
		defer release()
		root, err = guarded.OpenRoot(".")
		if err != nil {
			return nil, err
		}
	} else {
		root, err = os.OpenRoot(anchor)
		if err != nil {
			return nil, err
		}
	}
	if rel != "." {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			next, err := child(root, part)
			root.Close()
			if err != nil {
				return nil, err
			}
			root = next
		}
	}
	return root, nil
}

// Discover considers exactly two directory levels and one generation per session.
// The SQLite indicator is metadata only. Never read the ledger or any sidecar.
func Discover(root, acceptanceRoot string) (files []string, sqlite bool, warnings []string) {
	dir, err := sessions(root, acceptanceRoot)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			warnings = append(warnings, err.Error())
		}
		return
	}
	defer dir.Close()
	var walk func(*os.Root, int)
	walk = func(d *os.Root, depth int) {
		entries, err := fs.ReadDir(d.FS(), ".")
		if err != nil {
			warnings = append(warnings, err.Error())
			return
		}
		var best string
		var highest uint64
		for _, entry := range entries {
			name := entry.Name()
			if depth == 2 {
				v, ok := generation(name)
				if !ok || !entry.Type().IsRegular() || v < highest {
					continue
				}
				if best != "" && v == highest {
					warnings = append(warnings, fmt.Sprintf("DeepSeek Harness 会话同时存在两种编码，优先读取 Zstd 文件：%s", d.Name()))
					if !strings.HasSuffix(name, ".zstd") {
						continue
					}
				}
				best, highest = name, v
				continue
			}
			if !entry.IsDir() {
				continue
			}
			part, err := child(d, name)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			if depth == 0 && strings.EqualFold(name, ".segments") {
				info, err := part.Lstat("sessions.sqlite")
				if err == nil {
					sqlite = info.Mode().IsRegular()
				} else if !errors.Is(err, fs.ErrNotExist) {
					warnings = append(warnings, err.Error())
				}
			} else {
				walk(part, depth+1)
			}
			part.Close()
		}
		if best != "" {
			files = append(files, filepath.Join(d.Name(), best))
		}
	}
	walk(dir, 0)
	slices.Sort(files)
	return
}

// OpenInput checks layout and descriptor identity again at read time.
func OpenInput(path, root, acceptanceRoot string) (*os.File, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) || filepath.Clean(path) != path {
		return nil, errLayout
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 || strings.EqualFold(parts[0], ".segments") {
		return nil, errLayout
	}
	if _, ok := generation(parts[2]); !ok {
		return nil, errLayout
	}
	dir, err := sessions(root, acceptanceRoot)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	for _, part := range parts[:2] {
		dir, err = child(dir, part)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
	}
	before, err := dir.Lstat(parts[2])
	if err != nil {
		return nil, err
	}
	return discovery.OpenScopedRegularFile(dir, parts[2], before, path)
}
