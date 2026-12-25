//go:build windows

package qoder

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/windows/registry"
)

func defaultInstallRoots(app App) []string {
	var roots []string
	add := func(raw string) {
		raw = strings.Trim(strings.TrimSpace(raw), `"`)
		if raw == "" || !filepath.IsAbs(raw) {
			return
		}
		raw = filepath.Clean(raw)
		if isDir(raw) {
			roots = append(roots, raw)
		}
	}

	const uninstall = `Software\Microsoft\Windows\CurrentVersion\Uninstall`
	for _, branch := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		for _, base := range []string{uninstall, `Software\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`} {
			key, err := registry.OpenKey(branch, base, registry.ENUMERATE_SUB_KEYS)
			if err != nil {
				continue
			}
			names, err := key.ReadSubKeyNames(-1)
			_ = key.Close()
			if err != nil {
				continue
			}
			sort.Strings(names)
			for _, name := range names {
				entry, err := registry.OpenKey(branch, base+`\`+name, registry.QUERY_VALUE)
				if err != nil {
					continue
				}
				display, _, displayErr := entry.GetStringValue("DisplayName")
				location, _, _ := entry.GetStringValue("InstallLocation")
				uninstaller, _, _ := entry.GetStringValue("UninstallString")
				_ = entry.Close()
				if displayErr != nil || !matchesInstallDisplay(display, app) {
					continue
				}
				add(location)
				if dir := uninstallerDir(uninstaller); dir != "" {
					add(dir)
				}
			}
		}
	}

	name := "Qoder"
	if app == AppQoderCN {
		name = "Qoder CN"
	}
	for _, envName := range []string{"LOCALAPPDATA", "ProgramFiles", "ProgramFiles(x86)"} {
		base := os.Getenv(envName)
		if base == "" {
			continue
		}
		if envName == "LOCALAPPDATA" {
			add(filepath.Join(base, "Programs", name))
		} else {
			add(filepath.Join(base, name))
		}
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

func matchesInstallDisplay(display string, app App) bool {
	display = strings.ToLower(strings.TrimSpace(display))
	if app == AppQoderCN {
		return display == "qoder cn" || strings.HasPrefix(display, "qoder cn ") ||
			strings.HasPrefix(display, "qoder cn(")
	}
	if strings.HasPrefix(display, "qoder cn") {
		return false
	}
	return display == "qoder" || strings.HasPrefix(display, "qoder ")
}

func uninstallerDir(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var executable string
	if strings.HasPrefix(raw, `"`) {
		if end := strings.Index(raw[1:], `"`); end >= 0 {
			executable = raw[1 : end+1]
		}
	} else if end := strings.IndexAny(raw, " \t"); end >= 0 {
		executable = raw[:end]
	} else {
		executable = raw
	}
	executable = strings.TrimSpace(executable)
	if executable == "" || !filepath.IsAbs(executable) {
		return ""
	}
	return filepath.Dir(executable)
}
