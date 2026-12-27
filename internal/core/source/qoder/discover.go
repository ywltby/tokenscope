package qoder

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

// DiscoverResult contains candidate state.json paths discovered beneath a projects root.
type DiscoverResult struct {
	Files       []string
	Diagnostics []string
}

func openChildDir(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
		return nil, fs.ErrInvalid
	}
	next, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := next.Stat(".")
	if err == nil && !os.SameFile(before, after) {
		err = fs.ErrInvalid
	}
	if err != nil {
		return nil, errors.Join(err, next.Close())
	}
	return next, nil
}

func readDirNames(root *os.Root) ([]string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := dir.ReadDir(-1)
	closeErr := dir.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names, nil
}

// Discover walks <root>/<project>/<session>/state.json safely without following links.
func Discover(app App, root string, ledger *discovery.DirVisitLedger, acceptanceRoot string) (DiscoverResult, error) {
	agent, err := app.AgentKind()
	if err != nil {
		return DiscoverResult{}, err
	}
	if acceptanceRoot != "" {
		scoped, err := discovery.ScopedPath(root, acceptanceRoot)
		if err != nil {
			return DiscoverResult{}, err
		}
		root = scoped
	} else {
		root = filepath.Clean(root)
	}
	info, err := fsutil.InspectNoFollow(root)
	if errors.Is(err, fs.ErrNotExist) {
		return DiscoverResult{}, nil
	}
	if err != nil {
		return DiscoverResult{}, err
	}
	if info.Reparse || !info.IsDir {
		return DiscoverResult{}, fmt.Errorf("%s 目录不是普通目录: %s", app, root)
	}
	projectsRoot, release, err := discovery.OpenScopedRoot(root)
	if err != nil {
		return DiscoverResult{}, err
	}
	defer release()

	projectNames, err := readDirNames(projectsRoot)
	if err != nil {
		return DiscoverResult{}, err
	}
	var result DiscoverResult
	for _, projName := range projectNames {
		projRoot, err := openChildDir(projectsRoot, projName)
		if err != nil {
			if !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, fs.ErrNotExist) {
				result.Diagnostics = append(result.Diagnostics, fmt.Sprintf("%s: %v", filepath.Join(root, projName), err))
			}
			continue
		}
		projPath := filepath.Join(root, projName)
		if ledger != nil {
			canonical, canonErr := fsutil.CanonicalPath(projPath)
			if canonErr != nil {
				canonical = projPath
			}
			if ok, _ := ledger.EnterClaimDir(canonical, agent); !ok {
				_ = projRoot.Close()
				continue
			}
		}
		sessionNames, readErr := readDirNames(projRoot)
		if readErr != nil {
			_ = projRoot.Close()
			result.Diagnostics = append(result.Diagnostics, fmt.Sprintf("%s: %v", projPath, readErr))
			continue
		}
		for _, sessName := range sessionNames {
			sessRoot, err := openChildDir(projRoot, sessName)
			if err != nil {
				if !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, fs.ErrNotExist) {
					result.Diagnostics = append(result.Diagnostics, fmt.Sprintf("%s: %v", filepath.Join(projPath, sessName), err))
				}
				continue
			}
			stateInfo, statErr := sessRoot.Lstat("state.json")
			_ = sessRoot.Close()
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			statePath := filepath.Join(projPath, sessName, "state.json")
			if statErr != nil {
				result.Diagnostics = append(result.Diagnostics, fmt.Sprintf("%s: %v", statePath, statErr))
				continue
			}
			if stateInfo.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 || !stateInfo.Mode().IsRegular() {
				continue
			}
			if acceptanceRoot != "" {
				noFollow, nfErr := fsutil.InspectNoFollow(statePath)
				if nfErr != nil || noFollow.Reparse || noFollow.IsDir || noFollow.Links > 1 {
					result.Diagnostics = append(result.Diagnostics, fmt.Sprintf("%s: 不符合验收隔离文件约束", statePath))
					continue
				}
			}
			result.Files = append(result.Files, statePath)
		}
		_ = projRoot.Close()
	}
	slices.Sort(result.Files)
	return result, nil
}
