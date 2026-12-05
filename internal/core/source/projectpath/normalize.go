// Package projectpath derives lexical project identities without file access.
package projectpath

import (
	"strings"
	"unicode/utf8"
)

// Normalize returns a canonical project key, or false for an ambiguous path.
// It does not resolve symlinks, inspect the filesystem, or use the process cwd.
func Normalize(raw string) (string, bool) {
	if strings.IndexByte(raw, 0) >= 0 || !utf8.ValidString(raw) {
		return "", false
	}
	if len(raw) >= 2 && asciiLetter(raw[0]) && raw[1] == ':' {
		return windowsPath(raw)
	}
	if strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, `\\`) {
		return uncPath(raw)
	}
	if strings.HasPrefix(raw, "/") {
		return posixPath(raw)
	}
	if scheme, after, found := strings.Cut(raw, ":"); found && strings.EqualFold(scheme, "file") {
		return fileURI(after)
	}
	return "", false
}

func asciiLetter(b byte) bool { return (b|0x20) >= 'a' && (b|0x20) <= 'z' }

func asciiLower(text string) string {
	for i := range len(text) {
		if c := text[i]; c >= 'A' && c <= 'Z' {
			result := []byte(text)
			for j := i; j < len(result); j++ {
				if c := result[j]; c >= 'A' && c <= 'Z' {
					result[j] = c | 0x20
				}
			}
			return string(result)
		}
	}
	return text
}

func pathComponents(path string, windows bool) ([]string, bool) {
	parts := strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || (windows && r == '\\')
	})
	for _, part := range parts {
		if part == "." || part == ".." {
			return nil, false
		}
	}
	return parts, true
}

func windowsPath(path string) (string, bool) {
	if len(path) < 3 || !asciiLetter(path[0]) || path[1] != ':' || (path[2] != '/' && path[2] != '\\') {
		return "", false
	}
	parts, ok := pathComponents(path[2:], true)
	if !ok {
		return "", false
	}
	return string(path[0]&^0x20) + ":/" + strings.Join(parts, "/"), true
}

func posixPath(path string) (string, bool) {
	parts, ok := pathComponents(path, false)
	if !ok {
		return "", false
	}
	return "/" + strings.Join(parts, "/"), true
}

func uncPath(path string) (string, bool) {
	parts, ok := pathComponents(path[2:], true)
	if !ok || len(parts) < 2 || parts[0] == "?" {
		return "", false
	}
	parts[0] = asciiLower(parts[0])
	return "//" + strings.Join(parts, "/"), true
}

// ProjectRootTracker keeps the current session's project root and most
// recent normalized working directory. The zero value has neither.
type ProjectRootTracker struct {
	root, cwd string
	observed  bool
}

// Observe takes an already-normalized project path. Callers do not Observe
// invalid or missing working directories.
func (t *ProjectRootTracker) Observe(normalized string) {
	t.cwd = normalized
	if !t.observed || !underRoot(normalized, t.root) {
		t.root = normalized
	}
	t.observed = true
}

func underRoot(cwd, root string) bool {
	if cwd == root {
		return true
	}
	rest, found := strings.CutPrefix(cwd, root)
	return found && (strings.HasSuffix(root, "/") || strings.HasPrefix(rest, "/"))
}

func (t *ProjectRootTracker) Reset() { *t = ProjectRootTracker{} }

func (t *ProjectRootTracker) Root() (string, bool) { return t.root, t.observed }

func (t *ProjectRootTracker) CWD() (string, bool) { return t.cwd, t.observed }
