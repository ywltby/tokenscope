package discovery

import (
	"errors"
	"slices"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

// RowConfigPaths contains the original persisted path spellings. A resolved
// identity can coalesce multiple auto and manual origins on the same row.
type RowConfigPaths struct {
	Auto, Manual []string
}

// SetRowEnabled updates all selected origins without touching the source-wide
// switch. It only edits the caller's in-memory settings; no UI or writes.
func SetRowEnabled(cfg *settings.SourceConfig, paths RowConfigPaths, enabled bool) error {
	manual := false
	for i := range cfg.AdditionalPaths {
		e := &cfg.AdditionalPaths[i]
		if slices.Contains(paths.Manual, e.Path) {
			e.Enabled, manual = enabled, true
		}
	}
	if len(paths.Auto) == 0 && !manual {
		return errors.New("该行没有可操作的配置项（来源可能已变化，请重试）")
	}
	autoKeys := make(map[string]struct{}, len(paths.Auto))
	for _, p := range paths.Auto {
		autoKeys[lexicalKey(p)] = struct{}{}
	}
	if enabled {
		cfg.ExcludedAutoPaths = slices.DeleteFunc(cfg.ExcludedAutoPaths, func(p string) bool {
			_, matches := autoKeys[lexicalKey(p)]
			return matches
		})
	} else {
		for _, p := range paths.Auto {
			if !slices.ContainsFunc(cfg.ExcludedAutoPaths, func(q string) bool { return lexicalKey(p) == lexicalKey(q) }) {
				cfg.ExcludedAutoPaths = append(cfg.ExcludedAutoPaths, p)
			}
		}
	}
	return nil
}

// RemoveManualFromRow removes only the manual origins; automatic exclusions
// are preserved and so is the status of any automatic origin on this row.
func RemoveManualFromRow(cfg *settings.SourceConfig, paths RowConfigPaths) error {
	before := len(cfg.AdditionalPaths)
	cfg.AdditionalPaths = slices.DeleteFunc(cfg.AdditionalPaths, func(p settings.AdditionalSourcePath) bool {
		return slices.Contains(paths.Manual, p.Path)
	})
	if len(cfg.AdditionalPaths) == before {
		return errors.New("该行没有可移除的手动目录")
	}
	return nil
}

// RowExists checks the exact agent and the stable, already-resolved identity.
func RowExists(roots []ResolvedRoot, app model.AgentKind, id string) bool {
	return slices.ContainsFunc(roots, func(r ResolvedRoot) bool { return r.App == app && r.IdentityKey == id })
}
