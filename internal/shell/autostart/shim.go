//go:build acceptance

package autostart

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
)

type shimBackend struct {
	config acceptance.Config
}

func newBackend(_ string, cfg *acceptance.Config) (backend, error) {
	if cfg == nil {
		return nil, errors.New("自启替身需要已校验的验收根")
	}
	shim := shimBackend{config: *cfg}
	if _, err := shim.checkedPath(); err != nil {
		return nil, err
	}
	return shim, nil
}

func (s shimBackend) checkedPath() (string, error) {
	path, err := s.config.CheckedPath(filepath.Join(s.config.Root, "autostart-state.json"))
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("自启替身状态不是普通文件")
	}
	return path, nil
}

func (s shimBackend) status() (bool, error) {
	path, err := s.checkedPath()
	if err != nil {
		return false, err
	}
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, acceptance.RecordPath("autostart_read", path, map[string]any{"enabled": false})
	}
	if err != nil {
		return false, err
	}
	if !utf8.Valid(body) {
		return false, errors.New("自启替身状态不是 UTF-8")
	}
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(body, &saved); err != nil {
		return false, fmt.Errorf("自启替身状态损坏：%w", err)
	}
	var enabled *bool
	if err := json.Unmarshal(saved["enabled"], &enabled); err != nil || enabled == nil {
		return false, errors.New("自启替身状态缺少 enabled 布尔值")
	}
	return *enabled, acceptance.RecordPath("autostart_read", path, map[string]any{"enabled": *enabled})
}

func (s shimBackend) set(enabled bool) error {
	path, err := s.checkedPath()
	if err != nil {
		return err
	}
	body := []byte(fmt.Sprintf("{\"enabled\":%t}\n", enabled))
	if err := fsutil.AtomicWrite(path, body); err != nil {
		return err
	}
	return acceptance.RecordPath("autostart_write", path, map[string]any{"enabled": enabled})
}

func (s shimBackend) migrate() error {
	// The acceptance build has no access to either Run value.
	_, err := s.checkedPath()
	return err
}
