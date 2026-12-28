package settings

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
)

// SourceMigrationContext supplies the startup anchors explicitly. A production
// caller obtains them after paired consent. Tests inject isolated directories.
type SourceMigrationContext struct {
	Home string
	CWD  string
}

type ConvertedSourcePath struct {
	Agent   string // settings key, not the usage-event wire identifier
	OldDir  string
	Path    string
	Enabled bool
}

type SourcePathMigration struct {
	Converted    []ConvertedSourcePath
	OverlapNotes []string
	Changed      bool
}

type legacyMigrationSource struct {
	key     string
	agent   model.AgentKind
	enabled bool
	dir     string
}

// MigrateSourcePathsWith performs the v1 source-settings rewrite. It does
// not load a profile, change consent, or start discovery/collection.
func MigrateSourcePathsWith(path string, ctx SourceMigrationContext) (SourcePathMigration, error) {
	release, err := lockSettings(path)
	if err != nil {
		return SourcePathMigration{}, err
	}
	defer release()

	needs, err := legacySourcesToMigrate(path)
	if err != nil || len(needs) == 0 {
		return SourcePathMigration{}, err
	}

	result := SourcePathMigration{}
	replacements := make(map[model.AgentKind]SourceConfig, len(needs))
	for _, old := range needs {
		cfg := DefaultSourceConfig()
		cfg.Enabled = old.enabled
		if strings.TrimSpace(old.dir) != "" {
			resolved := old.dir
			if !filepath.IsAbs(resolved) {
				probe := joinLegacySourcePath(ctx.CWD, old.dir)
				if _, err := os.Stat(probe); err != nil {
					return SourcePathMigration{}, fmt.Errorf("旧配置 sources.%s.dir = %q 是相对路径，按当前工作目录 %s 解释为 %s，该目录不存在，无法保持原读取语义；请把该配置改为已存在的绝对路径后重试，或删除该行（本次迁移未改写设置文件）",
						old.key, old.dir, ctx.CWD, probe)
				}
				resolved = normalizeSourceSettingPath(probe)
			}
			cfg.AdditionalPaths = []AdditionalSourcePath{{Path: resolved, Enabled: old.enabled}}
			result.Converted = append(result.Converted, ConvertedSourcePath{Agent: old.key, OldDir: old.dir, Path: resolved, Enabled: old.enabled})
			if note := sourceOverlapNote(ctx.Home, old.key, resolved); note != "" {
				result.OverlapNotes = append(result.OverlapNotes, note)
			}
		}
		replacements[old.agent] = cfg
	}
	// Read the full settings only once the raw shape requires conversion;
	// non-legacy documents follow the legacy no-write/no-full-read contract.
	s, err := Load(path)
	if err != nil {
		return SourcePathMigration{}, err
	}
	for app, cfg := range replacements {
		*s.Sources.slot(app) = &cfg
	}
	if err := saveLocked(path, "source_path_migration", s); err != nil {
		return SourcePathMigration{}, err
	}
	result.Changed = true
	return result, nil
}

func sourceMigrationDocument(path string) (fieldTable, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		return readTOML(data)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fieldTable{}, fmt.Errorf("读设置失败: %w", err)
	}
	if legacy := legacyPath(path); legacy != "" {
		data, err = os.ReadFile(legacy)
		if err == nil {
			return readJSON(data)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fieldTable{}, fmt.Errorf("读遗留设置失败: %w", err)
		}
	}
	return fieldTable{}, nil
}

func legacySourcesToMigrate(path string) ([]legacyMigrationSource, error) {
	doc, err := sourceMigrationDocument(path)
	if err != nil {
		return nil, err
	}
	table, _, err := doc.children("sources")
	if err != nil {
		return nil, err
	}
	var result []legacyMigrationSource
	for _, candidate := range sources[:2] { // Only Claude and Codex have legacy v1 directory semantics.
		raw, present, err := table.children(candidate.key)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		var enabled, auto *bool
		var dir *string
		var excludes []string
		if err := raw.readAll(field{"enabled", &enabled}, field{"dir", &dir}, field{"auto_discover", &auto}); err != nil {
			return nil, err
		}
		paths, hasPaths, err := raw.array("additional_paths")
		if err != nil {
			return nil, err
		}
		for _, row := range paths {
			var p string
			var e bool
			have, err := row.read("path", &p)
			if err != nil {
				return nil, err
			}
			if !have {
				return nil, errors.New("additional_paths 缺少 path")
			}
			if _, err := row.read("enabled", &e); err != nil {
				return nil, err
			}
		}
		hasExcludes, err := raw.read("excluded_auto_paths", &excludes)
		if err != nil {
			return nil, err
		}
		if dir != nil && auto == nil && !hasExcludes && !hasPaths {
			result = append(result, legacyMigrationSource{key: candidate.key, agent: candidate.agent, dir: *dir, enabled: enabled == nil || *enabled})
		}
	}
	return result, nil
}

func joinLegacySourcePath(cwd, path string) string {
	if runtime.GOOS == "windows" {
		if filepath.VolumeName(path) != "" {
			// A drive-relative prefix replaces the left hand path in Rust.
			return path
		}
		if strings.HasPrefix(path, "\\") || strings.HasPrefix(path, "/") {
			return filepath.VolumeName(cwd) + path
		}
	}
	return filepath.Join(cwd, path)
}

func normalizeSourceSettingPath(path string) string {
	if canonical, err := filepath.EvalSymlinks(path); err == nil {
		if abs, err := filepath.Abs(canonical); err == nil {
			path = abs
		}
	} else if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if rest, ok := strings.CutPrefix(path, `\\?\UNC\`); ok {
		path = `\\` + rest
	} else {
		path = strings.TrimPrefix(path, `\\?\`)
	}
	return filepath.Clean(path)
}

func sourceOverlapNote(home, agent, resolved string) string {
	roots := []string{filepath.Join(home, ".claude", "projects")}
	if agent == "codex" {
		roots = []string{filepath.Join(home, ".codex", "sessions"), filepath.Join(home, ".codex", "archived_sessions")}
	}
	key := strings.ToLower(normalizeSourceSettingPath(resolved))
	for _, root := range roots {
		rootKey := strings.ToLower(normalizeSourceSettingPath(root))
		var relation string
		switch {
		case key == rootKey:
			relation = "相同"
		case strings.HasPrefix(rootKey, key) || strings.HasPrefix(key, rootKey):
			// This is the legacy migration notice, not the save-time
			// validator or discovery's component-scoped ownership test.
			relation = "嵌套"
		default:
			continue
		}
		return fmt.Sprintf("迁移后的追加目录 %s 与 %s 默认根 %s %s：自动发现已开启，重叠部分每轮只会解析一次；如不需要可移除该追加目录或关闭自动发现", resolved, agent, root, relation)
	}
	return ""
}

type AdditionalPathRejectKind string

const (
	AdditionalPathAlreadyExists AdditionalPathRejectKind = "already_exists"
	AdditionalPathNested        AdditionalPathRejectKind = "nested"
)

type AdditionalPathReject struct {
	Kind     AdditionalPathRejectKind
	Existing string
}

func (e *AdditionalPathReject) Error() string {
	if e.Kind == AdditionalPathAlreadyExists {
		return "目录已在列表中：" + e.Existing
	}
	return "目录与已有目录存在嵌套关系：" + e.Existing
}

// CheckAdditionalPath includes all rows supplied by the caller, including
// disabled and missing paths. It preserves the first conflict in input order.
func CheckAdditionalPath(existing []string, newPath string) error {
	norm := normalizeSourceSettingPath(newPath)
	for _, other := range existing {
		record := normalizeSourceSettingPath(other)
		if strings.EqualFold(norm, record) {
			return &AdditionalPathReject{Kind: AdditionalPathAlreadyExists, Existing: other}
		}
		if sourcePathContains(norm, record) || sourcePathContains(record, norm) {
			return &AdditionalPathReject{Kind: AdditionalPathNested, Existing: other}
		}
	}
	return nil
}

func sourcePathContains(parent, child string) bool {
	volume := filepath.VolumeName(parent)
	childVolume := filepath.VolumeName(child)
	if !strings.EqualFold(volume, childVolume) {
		return false
	}
	parent = strings.TrimRight(filepath.ToSlash(parent[len(volume):]), "/")
	child = filepath.ToSlash(child[len(childVolume):])
	return strings.HasPrefix(child, parent+"/")
}

// ValidateAdditionalPathShape returns the user's trimmed spelling. Missing
// absolute roots stay legal and are diagnosed by discovery, not by saving.
func ValidateAdditionalPathShape(raw, home string) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "" {
		return "", errors.New(`目录不能为空：请填写日志根的绝对路径（如 D:\history\claude\projects）`)
	}
	clean := filepath.Clean(path)
	if filepath.Dir(clean) == clean || clean == "/" || clean == `\` {
		return "", fmt.Errorf(`目录不能是整盘根：%s；请填写具体的日志目录（如 D:\history\claude\projects）`, path)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf(`目录必须是绝对路径：%s 是相对路径；请填写完整路径（如 D:\history\claude\projects）`, path)
	}
	if strings.EqualFold(normalizeSourceSettingPath(path), normalizeSourceSettingPath(home)) {
		return "", fmt.Errorf(`目录不能是整个用户主目录 %s：请填写其中的日志子目录（如 .claude\projects）`, home)
	}
	return path, nil
}
