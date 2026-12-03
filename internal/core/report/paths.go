package report

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

func normalizePath(path string) string {
	if p, err := discovery.CanonicalPath(path); err == nil {
		return p
	}
	if p, err := filepath.Abs(path); err == nil {
		return p
	}
	return filepath.Clean(path)
}

func normalizePathKey(path string) string { return strings.ToLower(normalizePath(path)) }

// Guard owned files before any history writer, pricing reader or index writer
// can use an acceptance-injected path. Missing files under an ordinary parent
// are expected. The caller must have already bootstrapped the fixture root.
func checkOwnedFixturePath(path, root string) error {
	if root == "" {
		return nil
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("验收应用路径不是绝对路径: %s", path)
	}
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '\\' || r == '/' }) {
		if part == ".." {
			return fmt.Errorf("验收应用路径含上级分量: %s", path)
		}
	}
	if _, err := discovery.ScopedPath(filepath.Dir(path), root); err != nil {
		return fmt.Errorf("验收应用路径父目录未隔离: %w", err)
	}
	info, err := fsutil.InspectNoFollow(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Reparse || info.IsDir || info.Links > 1 {
		return fmt.Errorf("验收应用文件不是独占普通文件: %s", path)
	}
	return nil
}

func sourceIsDir(path, root string) bool {
	if root != "" {
		_, err := discovery.ReadScopedDirectory(path, root)
		return err == nil
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
