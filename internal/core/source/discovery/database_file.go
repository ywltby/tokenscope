package discovery

import (
	"errors"
	"io/fs"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
)

// BlocksDatabasePath excludes invalid paths and TokenScope-owned data before
// the source discovery layer opens any handles for the database.
func (c Context) BlocksDatabasePath(path string) bool {
	if !validDBPath(path) {
		return true
	}
	for _, dir := range []string{c.DataDir, defaultDataDir(c.Home)} {
		if dir == "" {
			continue
		}
		rel, err := filepath.Rel(dir, path)
		if err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

func defaultDataDir(home string) string {
	if strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".tokenscope")
}

func zcodeDB(root string) string {
	return filepath.Join(root, "cli", "db", "db.sqlite")
}

func validDBPath(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	volume := filepath.VolumeName(path)
	if runtime.GOOS == "windows" && (len(volume) != 2 || volume[1] != ':') {
		return false
	}
	parts := splitLedgerPath(path[len(volume):])
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if part == "." || part == ".." || !validScopedComponent(part) {
			return false
		}
	}
	return true
}

// ProbeDatabaseFile checks metadata only. Keep the original spelling for the
// protected capture, which checks ancestor handles and link counts again.
func ProbeDatabaseFile(path, acceptanceRoot string) RootProbe {
	if err := ValidateDatabasePath(path, acceptanceRoot); err != nil {
		return RootProbe{State: NoPermission, Detail: err.Error()}
	}
	clean := filepath.Clean(path)
	// Pin the original directory chain and inspect the final component without
	// following it. A missing database is a normal discovery result.
	_, release, err := openAcceptanceRoot(filepath.Dir(clean))
	if err != nil {
		return dbProbeError(err)
	}
	defer release()
	info, err := fsutil.InspectNoFollow(clean)
	if err != nil {
		return dbProbeError(err)
	}
	if info.Reparse || info.IsDir || info.Links > 1 {
		return RootProbe{State: NotAFile, Detail: "数据库候选不是独立的普通文件"}
	}
	return RootProbe{State: Ready, Canonical: clean}
}

// ValidateDatabasePath validates syntax and scope without opening the path.
// Capture must still reject redirected directories and linked files.
func ValidateDatabasePath(path, acceptanceRoot string) error {
	if !validDBPath(path) {
		return errors.New("数据库路径无效")
	}
	if acceptanceRoot == "" {
		return nil
	}
	scope, err := newAcceptanceScope(acceptanceRoot)
	if err != nil {
		return errors.New("数据库隔离根无效")
	}
	if _, err = scope.relativeParts(path); err != nil {
		return errors.New("数据库路径越出隔离范围")
	}
	return nil
}

func dbProbeError(err error) RootProbe {
	if errors.Is(err, fs.ErrNotExist) {
		return RootProbe{State: Missing}
	}
	return RootProbe{State: NoPermission, Detail: err.Error()}
}
