//go:build !windows

package qoder

import (
	"os"
	"path/filepath"
	"strings"
)

func defaultInstallRoots(app App) []string {
	name := "Qoder"
	if app == AppQoderCN {
		name = "Qoder CN"
	}
	var roots []string
	add := func(path string) {
		path = filepath.Clean(path)
		if isDir(path) {
			roots = append(roots, path)
		}
	}
	if macResources := "/Applications/" + name + ".app/Contents"; isDir(macResources) {
		add(macResources)
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, "Applications", name+".app", "Contents"))
		add(filepath.Join(home, ".local", "share", name))
	}
	seen := make(map[string]bool, len(roots))
	unique := roots[:0]
	for _, root := range roots {
		key := strings.ToLower(root)
		if !seen[key] {
			seen[key] = true
			unique = append(unique, root)
		}
	}
	return unique
}
