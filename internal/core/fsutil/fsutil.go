// Package fsutil provides durable replacement of TokenScope-owned files and
// metadata inspection without following the final path component.
package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// PathInfo describes the opened path itself. Links, Attributes, VolumeSerial,
// and FileIndex are reported by Windows, and zero when unavailable.
type PathInfo struct {
	IsDir, Reparse                  bool
	Links, Attributes, VolumeSerial uint32
	FileIndex, Size                 uint64
	Modified                        time.Time
}

// AtomicWrite stages data in the target directory, flushes it, and then
// replaces the target. A failed replacement leaves the old target alone.
func AtomicWrite(path string, data []byte) (result error) {
	if path == "" {
		return errors.New("原子写入目标不能为空")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("创建目标目录 %q：%w", dir, err)
	}

	stage, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return fmt.Errorf("创建原子写临时文件：%w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if err := stage.Close(); err != nil && !errors.Is(err, fs.ErrClosed) {
			result = errors.Join(result, fmt.Errorf("关闭原子写临时文件：%w", err))
		}
		// This is rollback of this write's own staging file, never cleanup
		// of an existing target or the encompassing directory.
		if err := os.Remove(stage.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("回滚原子写临时文件 %q：%w", stage.Name(), err))
		}
	}()

	if _, err := stage.Write(data); err != nil {
		return fmt.Errorf("写入原子写临时文件：%w", err)
	}
	if err := stage.Sync(); err != nil {
		return fmt.Errorf("刷盘原子写临时文件：%w", err)
	}
	if err := stage.Close(); err != nil {
		return fmt.Errorf("关闭原子写临时文件：%w", err)
	}
	if err := replaceFile(stage.Name(), path); err != nil {
		return fmt.Errorf("原子替换 %q：%w", path, err)
	}
	committed = true
	return nil
}
