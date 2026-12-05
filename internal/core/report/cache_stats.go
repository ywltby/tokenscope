package report

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
)

type CacheInfo struct {
	Path   string `json:"path"`
	Files  uint64 `json:"files"`
	Events uint64 `json:"events"`
}

// CacheStats reads application-owned history counters without creating a
// database if none exists, and never consults source settings or logs.
func (s *Service) CacheStats(ctx context.Context, opts SummaryOptions) (CacheInfo, error) {
	if strings.TrimSpace(opts.DataDir) == "" {
		return CacheInfo{}, errors.New("缓存统计需要显式指定 TokenScope 数据目录")
	}
	resolved, err := opts.withSourceScope()
	if err != nil {
		return CacheInfo{}, err
	}
	path := optionPath(resolved.HistoryPath, resolved.DataDir, "history.db")
	for _, name := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err := checkOwnedFixturePath(name, resolved.AcceptanceRoot); err != nil {
			return CacheInfo{}, err
		}
	}
	out := CacheInfo{Path: path}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return CacheInfo{}, err
	}
	db, err := s.openHistory(ctx, path)
	if err != nil {
		return CacheInfo{}, fmt.Errorf("打开用量历史库失败: %w", err)
	}
	out.Files, err = db.SourceFileCount(ctx)
	if err != nil {
		return CacheInfo{}, err
	}
	for _, app := range statusAgentOrder {
		count, err := db.EventCountOf(ctx, app)
		if err != nil {
			return CacheInfo{}, err
		}
		out.Events, err = model.CheckedAddU64(out.Events, count)
		if err != nil {
			return CacheInfo{}, err
		}
	}
	return out, nil
}

// RebuildCache forces one pass under the already selected source plan.
// Resetting the source ledger never removes historical use or imported rows.
func (s *Service) RebuildCache(ctx context.Context, opts SummaryOptions) (CacheInfo, error) {
	opts.Refresh, opts.resetFingerprints = true, true
	if _, _, err := s.CollectOnly(ctx, opts); err != nil {
		return CacheInfo{}, err
	}
	return s.CacheStats(ctx, opts)
}
