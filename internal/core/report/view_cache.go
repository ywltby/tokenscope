package report

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

func ViewCachePath(dataDir string) string { return filepath.Join(dataDir, "view-cache.json") }

func viewCacheScope(path string, acceptanceRoot []string) (string, error) {
	if len(acceptanceRoot) == 0 {
		return "", nil
	}
	if len(acceptanceRoot) != 1 || acceptanceRoot[0] == "" {
		return "", errors.New("视图缓存需要有效的验收隔离根")
	}
	root := acceptanceRoot[0]
	return root, checkOwnedFixturePath(path, root)
}

// LoadViewCache returns nil for a missing snapshot. It does not interpret the
// view's version or decode exact JSON number tokens through floating point.
// If provided, acceptanceRoot confines the read to application-owned paths.
func LoadViewCache(path string, acceptanceRoot ...string) (json.RawMessage, error) {
	root, err := viewCacheScope(path, acceptanceRoot)
	if err != nil {
		return nil, err
	}
	var data []byte
	if root == "" {
		if _, err := os.Stat(path); err != nil {
			// Like Path::exists, a failed existence probe isn't a snapshot.
			return nil, nil
		}
		data, err = os.ReadFile(path)
	} else {
		var file *os.File
		file, err = discovery.OpenAcceptanceInput(path, root)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err == nil {
			data, err = io.ReadAll(file)
			err = errors.Join(err, file.Close())
		}
	}
	if err != nil {
		return nil, fmt.Errorf("读视图缓存失败: %s: %w", path, err)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("读视图缓存失败: %s: 无效 UTF-8", path)
	}
	if !validViewJSON(data) {
		return nil, fmt.Errorf("视图快照解析失败: %s: 无效 JSON", path)
	}
	return json.RawMessage(data), nil
}

// SaveViewCache validates opaque JSON, then replaces the old copy atomically.
// No JSON scalar is converted or inferred from the view's version.
func SaveViewCache(path string, payload json.RawMessage, acceptanceRoot ...string) error {
	if _, err := viewCacheScope(path, acceptanceRoot); err != nil {
		return err
	}
	if !validViewJSON(payload) {
		return fmt.Errorf("视图快照解析失败: %s: 无效 JSON", path)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, bytes.TrimSpace(payload), "", "  "); err != nil {
		return fmt.Errorf("视图快照解析失败: %s: %w", path, err)
	}
	if err := fsutil.AtomicWrite(path, pretty.Bytes()); err != nil {
		return fmt.Errorf("写视图缓存失败: %s: %w", path, err)
	}
	return nil
}

func validViewJSON(data []byte) bool {
	return jsontext.Value(data).IsValid(jsontext.AllowDuplicateNames(true))
}
