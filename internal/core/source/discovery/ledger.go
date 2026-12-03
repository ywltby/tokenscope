package discovery

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/model"
)

// DirVisitLedger is local to one discovery pass. A recursive claim only
// deduplicates the same app; file-ownership arbitration happens after the walk.
type DirVisitLedger struct {
	dirs          map[string]directoryVisit
	resolvedRoots bool
}

type directoryVisit struct {
	first model.AgentKind
	apps  map[model.AgentKind]struct{}
}

// NewDirVisitLedger enables cross-app root visits if conflicts between explicit
// roots have already been excluded by the discovery plan. The zero value uses
// the legacy fallback that rejects a root previously visited by another app.
func NewDirVisitLedger(resolvedRoots bool) *DirVisitLedger {
	return &DirVisitLedger{resolvedRoots: resolvedRoots}
}

// EnterRoot records a canonical configured root and returns the app responsible
// for denying a repeated visit, if any.
func (l *DirVisitLedger) EnterRoot(canonical string, app model.AgentKind) (bool, model.AgentKind) {
	return l.enter(canonical, app, l.resolvedRoots)
}

// EnterClaimDir allows each app one visit to a physical directory.
func (l *DirVisitLedger) EnterClaimDir(canonical string, app model.AgentKind) (bool, model.AgentKind) {
	return l.enter(canonical, app, true)
}

func (l *DirVisitLedger) enter(path string, app model.AgentKind, allowOtherApp bool) (bool, model.AgentKind) {
	if l.dirs == nil {
		l.dirs = make(map[string]directoryVisit)
	}
	key := strings.ToLower(filepath.Clean(path))
	visit, seen := l.dirs[key]
	if !seen {
		visit = directoryVisit{first: app, apps: map[model.AgentKind]struct{}{app: {}}}
		l.dirs[key] = visit
		return true, ""
	}
	if _, visited := visit.apps[app]; visited {
		return false, app
	}
	if !allowOtherApp {
		return false, visit.first
	}
	visit.apps[app] = struct{}{}
	return true, ""
}

// WalkResult contains candidate access paths, not permission to open them or
// resolved file ownership. No JSONL content is accessed by discovery.
type WalkResult struct {
	Files       []string
	Diagnostics []string
}

// WalkJSONLGuarded walks directories without following any unvalidated link
// when an acceptance root is supplied. Ordinary discovery follows links so
// that files shared by multiple agents can be quarantined at the file layer.
func WalkJSONLGuarded(root string, app model.AgentKind, ledger *DirVisitLedger, acceptanceRoot string) WalkResult {
	if acceptanceRoot == "" {
		return walkJSONL(root, app, ledger, nil, os.ReadDir)
	}
	scope, err := newAcceptanceScope(acceptanceRoot)
	if err != nil {
		return WalkResult{Diagnostics: []string{fmt.Sprintf("验收来源隔离检查失败：%v", err)}}
	}
	return walkJSONL(root, app, ledger, scope, scope.readDir)
}

func walkJSONL(root string, app model.AgentKind, ledger *DirVisitLedger, scope *acceptanceScope, readDir func(string) ([]os.DirEntry, error)) (out WalkResult) {
	if ledger == nil {
		ledger = NewDirVisitLedger(false)
	}
	var canonical string
	if scope != nil {
		var err error
		canonical, err = scope.resolve(root)
		if err != nil {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("验收来源隔离检查失败：%v", err))
			return out
		}
		// Use the already resolved path for scoped enumeration.
		root = canonical
	} else {
		canonical = ordinaryDirIdentity(root)
	}
	if fresh, prior := ledger.EnterRoot(canonical, app); !fresh {
		if prior != app {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("根 %s 已被 %s 来源遍历：跨应用来源根重叠，本轮隔离该根", root, prior))
		}
		return out
	}
	stack := []string{root}
	for len(stack) != 0 {
		index := len(stack) - 1
		dir := stack[index]
		stack = stack[:index]
		entries, err := readDir(dir)
		if err != nil {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("无法读取目录 %s：%v", dir, err))
		}
		for _, entry := range entries {
			child := filepath.Join(dir, entry.Name())
			if scope != nil {
				target, err := scope.entry(child, false)
				if err != nil {
					out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("验收来源隔离检查失败 %s：%v", child, err))
					continue
				}
				if target.dir {
					if fresh, _ := ledger.EnterClaimDir(target.path, app); fresh {
						stack = append(stack, target.path)
					}
				} else if target.regular && isWalkJSONL(child) {
					out.Files = append(out.Files, child)
				}
				continue
			}
			reparse := entry.Type()&os.ModeSymlink != 0
			if !reparse && (entry.IsDir() || entry.Type()&os.ModeIrregular != 0) {
				// Go may expose a Windows junction as either a directory or
				// ModeIrregular. Inspect attributes without opening its target.
				info, err := fsutil.InspectNoFollow(child)
				if err != nil {
					out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("读取 %s 类型失败：%v", child, err))
					continue
				}
				reparse = info.Reparse && info.IsDir
			}
			if reparse {
				target, err := canonicalLedgerPath(child)
				if err != nil {
					out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("链接 %s 目标无法解析（失效链接），已跳过", child))
					continue
				}
				target, err = filepath.Abs(target)
				if err != nil {
					out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("链接 %s 目标不可读：%v", child, err))
					continue
				}
				info, err := os.Stat(target)
				if err != nil {
					out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("链接 %s 目标不可读：%v", child, err))
					continue
				}
				if info.IsDir() {
					if fresh, _ := ledger.EnterClaimDir(target, app); fresh {
						stack = append(stack, target)
					}
				} else if isWalkJSONL(child) {
					out.Files = append(out.Files, child)
				}
				continue
			}
			if entry.IsDir() {
				if fresh, _ := ledger.EnterClaimDir(ordinaryDirIdentity(child), app); fresh {
					stack = append(stack, child)
				}
			} else if entry.Type().IsRegular() && isWalkJSONL(child) {
				out.Files = append(out.Files, child)
			}
		}
	}
	return out
}

func isWalkJSONL(path string) bool {
	// Rust Path::extension treats a standalone dotfile as extensionless.
	ext := filepath.Ext(path)
	const jsonl = ".jsonl"
	if len(ext) != len(jsonl) || len(ext) == len(filepath.Base(path)) {
		return false
	}
	for i := range len(jsonl) {
		c := ext[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != jsonl[i] {
			return false
		}
	}
	return true
}

func ordinaryDirIdentity(path string) string {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if canonical, err := canonicalLedgerPath(absolute); err == nil {
		return canonical
	}
	return absolute
}

var errAcceptanceEscape = errors.New("path leaves the acceptance root")

type acceptanceScope struct{ root string }

type scopedEntry struct {
	path    string
	dir     bool
	regular bool
	entries []os.DirEntry
}

func newAcceptanceScope(root string) (*acceptanceScope, error) {
	if !filepath.IsAbs(root) || hasParentPathComponent(root) || filepath.Clean(root) == filepath.Dir(root) {
		return nil, fmt.Errorf("%w: invalid acceptance root %q", errAcceptanceEscape, root)
	}
	return &acceptanceScope{root: filepath.Clean(root)}, nil
}

func (scope *acceptanceScope) resolve(path string) (string, error) {
	entry, err := scope.entry(path, false)
	if err != nil {
		return "", err
	}
	return entry.path, err
}

func (scope *acceptanceScope) readDir(path string) ([]os.DirEntry, error) {
	entry, err := scope.entry(path, true)
	return entry.entries, err
}

func (scope *acceptanceScope) relativeParts(path string) ([]string, error) {
	volume := filepath.VolumeName(path)
	rootVolume := filepath.VolumeName(scope.root)
	if !filepath.IsAbs(path) || !sameScopedComponent(volume, rootVolume) {
		return nil, fmt.Errorf("%w: %q", errAcceptanceEscape, path)
	}
	pending := splitLedgerPath(path[len(volume):])
	rootParts := splitLedgerPath(scope.root[len(rootVolume):])
	for _, part := range rootParts {
		for len(pending) != 0 && pending[0] == "." {
			pending = pending[1:]
		}
		if len(pending) == 0 || !sameScopedComponent(part, pending[0]) {
			return nil, fmt.Errorf("%w: %q", errAcceptanceEscape, path)
		}
		pending = pending[1:]
	}
	return pending, nil
}

func (scope *acceptanceScope) entry(path string, enumerate bool) (scopedEntry, error) {
	return scope.visitEntry(path, func(root *os.Root, relative string, info fs.FileInfo, entry *scopedEntry) error {
		return finishScopedEntry(root, relative, info, enumerate, entry)
	})
}

func (scope *acceptanceScope) visitEntry(path string, visit func(*os.Root, string, fs.FileInfo, *scopedEntry) error) (scopedEntry, error) {
	pending, err := scope.relativeParts(path)
	if err != nil {
		return scopedEntry{}, err
	}
	root, closeRoot, err := openAcceptanceRoot(scope.root)
	if err != nil {
		return scopedEntry{}, err
	}
	defer closeRoot()

	// Resolve one component at a time. The only operation on a reparse point
	// itself is a no-follow metadata/link read from the anchored root. Its
	// destination is validated before consulting the filesystem again.
	const maxLinks = 40
	var prefix []string
	var info fs.FileInfo
	for followed := 0; len(pending) != 0; {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case ".":
			continue
		case "..":
			// Apply parents to the resolved route, never a filepath.Clean
			// of the original path before junctions have been interpreted.
			if len(prefix) == 0 {
				return scopedEntry{}, fmt.Errorf("%w: %q", errAcceptanceEscape, path)
			}
			prefix = prefix[:len(prefix)-1]
			info = nil
			continue
		}
		if !validScopedComponent(part) {
			return scopedEntry{}, fmt.Errorf("%w: invalid component %q", errAcceptanceEscape, part)
		}
		candidate := filepath.Join(filepath.Join(prefix...), part)
		info, err = root.Lstat(candidate)
		if err != nil {
			return scopedEntry{}, err
		}
		if scopedReparse(info) {
			followed++
			if followed > maxLinks {
				return scopedEntry{}, fmt.Errorf("link cycle or too many links: %s", path)
			}
			raw, err := root.Readlink(candidate)
			if err != nil {
				return scopedEntry{}, fmt.Errorf("unreadable reparse point %q: %w", filepath.Join(scope.root, candidate), err)
			}
			var target []string
			if filepath.IsAbs(raw) {
				target, err = scope.relativeParts(raw)
				if err != nil {
					return scopedEntry{}, fmt.Errorf("link %q: %w", filepath.Join(scope.root, candidate), err)
				}
				prefix = prefix[:0]
			} else {
				if raw == "" || filepath.VolumeName(raw) != "" || os.IsPathSeparator(raw[0]) {
					return scopedEntry{}, fmt.Errorf("%w: %q -> %q", errAcceptanceEscape, path, raw)
				}
				target = splitLedgerPath(raw)
			}
			pending = append(target, pending...)
			info = nil
			continue
		}
		if len(pending) != 0 && !info.IsDir() {
			return scopedEntry{}, &os.PathError{Op: "resolve", Path: path, Err: fs.ErrNotExist}
		}
		prefix = append(prefix, part)
	}
	relative := filepath.Join(prefix...)
	if relative == "" {
		relative = "."
	}
	if info == nil {
		info, err = root.Lstat(relative)
		if err != nil {
			return scopedEntry{}, err
		}
	}
	if scopedReparse(info) {
		return scopedEntry{}, fmt.Errorf("reparse point changed while resolving %q", path)
	}
	entry := scopedEntry{path: filepath.Join(scope.root, relative), dir: info.IsDir(), regular: info.Mode().IsRegular()}
	err = visit(root, relative, info, &entry)
	return entry, err
}

func splitLedgerPath(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r < 128 && os.IsPathSeparator(byte(r)) })
}

func hasParentPathComponent(path string) bool {
	for _, part := range splitLedgerPath(path) {
		if part == ".." {
			return true
		}
	}
	return false
}

var openAcceptanceRoot = openPortableAcceptanceRoot
var canonicalLedgerPath = filepath.EvalSymlinks
var scopedReparse = func(info fs.FileInfo) bool { return info.Mode()&os.ModeSymlink != 0 }
var validScopedComponent = filepath.IsLocal
var sameScopedComponent = func(a, b string) bool { return a == b }
var finishScopedEntry = finishPortableScopedEntry

func openPortableAcceptanceRoot(path string) (*os.Root, func(), error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, nil, err
	}
	if real != path {
		return nil, nil, fmt.Errorf("acceptance root is redirected: %q", path)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, nil, err
	}
	return root, func() { _ = root.Close() }, nil
}

func finishPortableScopedEntry(root *os.Root, path string, _ fs.FileInfo, enumerate bool, out *scopedEntry) error {
	if !enumerate {
		return nil
	}
	if !out.dir {
		return &os.PathError{Op: "enumerate", Path: out.path, Err: fs.ErrInvalid}
	}
	f, err := root.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	out.entries, err = f.ReadDir(-1)
	return err
}
