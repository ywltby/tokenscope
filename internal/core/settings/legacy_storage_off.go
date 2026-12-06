//go:build !acceptance

package settings

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

func legacyStorageDir(_ *acceptance.Config) (string, error) {
	base := os.Getenv("LOCALAPPDATA")
	if !filepath.IsAbs(base) {
		return "", errors.New("旧偏好迁移需要绝对 LOCALAPPDATA 路径")
	}
	return levelDBPath(filepath.Join(base, "io.github.ywltby.tokenscope")), nil
}
