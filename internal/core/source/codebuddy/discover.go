package codebuddy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

var errBoundary = errors.New("CodeBuddy 路径不在允许的会话布局内")

// The resolver passes a confirmed physical projects root. Open it once and
// anchor subsequent directory and file operations to verified handles.
func openProjects(path, acceptanceRoot string) (*os.Root, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errBoundary
	}
	anchor := filepath.VolumeName(path) + string(filepath.Separator)
	if acceptanceRoot != "" {
		anchor = acceptanceRoot
	}
	relative, err := filepath.Rel(anchor, path)
	if err != nil || !filepath.IsLocal(relative) {
		return nil, errBoundary
	}
	var root *os.Root
	if acceptanceRoot != "" {
		guarded, release, openErr := discovery.OpenScopedRoot(anchor)
		if openErr != nil {
			return nil, openErr
		}
		root, err = guarded.OpenRoot(".")
		release()
	} else {
		root, err = os.OpenRoot(anchor)
	}
	if err != nil {
		return nil, err
	}
	if relative == "." {
		return root, nil
	}
	for _, name := range strings.Split(relative, string(filepath.Separator)) {
		next, openErr := openDirectory(root, name)
		root.Close()
		if openErr != nil {
			return nil, openErr
		}
		root = next
	}
	return root, nil
}

// Pin each directory in the fixed layout. A substituted link must neither
// escape the root nor redirect a session to an unrelated in-root directory.
func openDirectory(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, errBoundary
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := dir.Stat(".")
	if err == nil && !os.SameFile(before, after) {
		err = errBoundary
	}
	if err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return dir, nil
}

func directoryEntries(dir *os.Root) ([]os.DirEntry, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	entries, readErr := f.ReadDir(-1)
	return entries, errors.Join(readErr, f.Close())
}

func transcriptName(name string) bool {
	ext := filepath.Ext(name)
	return len(name) > len(".jsonl") && (ext == ".jsonl" || runtime.GOOS == "windows" && strings.EqualFold(ext, ".jsonl"))
}

// Discover enumerates project roots, their main transcripts and only the
// immediate subagents directory corresponding to each discovered main.
func Discover(projectsRoot string, ledger *discovery.DirVisitLedger, acceptanceRoot string) discovery.WalkResult {
	var out discovery.WalkResult
	root, err := openProjects(projectsRoot, acceptanceRoot)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("CodeBuddy 会话根不可读：%v", err))
		}
		return out
	}
	defer root.Close()
	if ledger == nil {
		ledger = discovery.NewDirVisitLedger(false)
	}
	if fresh, prior := ledger.EnterRoot(root.Name(), model.CodeBuddyCLI); !fresh {
		if prior != model.CodeBuddyCLI {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("CodeBuddy 会话根与 %s 重叠", prior))
		}
		return out
	}
	entries, err := directoryEntries(root)
	if err != nil {
		out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("CodeBuddy 会话根无法枚举：%v", err))
		return out
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		project, err := openDirectory(root, entry.Name())
		if err != nil {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("CodeBuddy 项目目录不可用：%v", err))
			continue
		}
		if fresh, _ := ledger.EnterClaimDir(project.Name(), model.CodeBuddyCLI); fresh {
			discoverProject(project, ledger, &out)
		}
		project.Close()
	}
	slices.Sort(out.Files)
	return out
}

func discoverProject(project *os.Root, ledger *discovery.DirVisitLedger, out *discovery.WalkResult) {
	entries, err := directoryEntries(project)
	if err != nil {
		out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("CodeBuddy 项目目录无法枚举：%v", err))
		return
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !transcriptName(entry.Name()) {
			continue
		}
		out.Files = append(out.Files, filepath.Join(project.Name(), entry.Name()))
		session, err := openDirectory(project, strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("CodeBuddy 会话子目录不可用：%v", err))
			}
			continue
		}
		sub, err := openDirectory(session, "subagents")
		session.Close()
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("CodeBuddy 子代理目录不可用：%v", err))
			}
			continue
		}
		if fresh, _ := ledger.EnterClaimDir(sub.Name(), model.CodeBuddyCLI); fresh {
			children, err := directoryEntries(sub)
			if err != nil {
				out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("CodeBuddy 子代理目录无法枚举：%v", err))
			}
			for _, child := range children {
				if child.Type().IsRegular() && transcriptName(child.Name()) {
					out.Files = append(out.Files, filepath.Join(sub.Name(), child.Name()))
				}
			}
		}
		sub.Close()
	}
}

// OpenInput rechecks both the layout and the readable descriptor. A
// subagent without its matching main transcript is outside the source.
func OpenInput(path, projectsRoot, acceptanceRoot string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errBoundary
	}
	rel, err := filepath.Rel(projectsRoot, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errBoundary
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if (len(parts) != 2 && (len(parts) != 4 || parts[2] != "subagents")) || !transcriptName(parts[len(parts)-1]) {
		return nil, errBoundary
	}
	root, err := openProjects(projectsRoot, acceptanceRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := root
	for i, name := range parts[:len(parts)-1] {
		if i == 1 {
			main, err := dir.Lstat(name + ".jsonl")
			if err != nil {
				return nil, err
			}
			if !main.Mode().IsRegular() {
				return nil, errBoundary
			}
		}
		dir, err = openDirectory(dir, name)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
	}
	name := parts[len(parts)-1]
	before, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	return discovery.OpenScopedRegularFile(dir, name, before, path)
}
