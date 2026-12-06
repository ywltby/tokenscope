//go:build acceptance

package settings

import (
	"errors"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

func legacyStorageDir(cfg *acceptance.Config) (string, error) {
	if cfg == nil {
		return "", errors.New("验收旧偏好迁移需要已校验隔离根")
	}
	dir, err := acceptance.LegacyWebViewDir(*cfg)
	if err != nil {
		return "", err
	}
	return levelDBPath(dir), nil
}
