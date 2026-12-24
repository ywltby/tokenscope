//go:build windows

package antigravityide

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/windows/registry"
)

func installedIDEApplicationRoots() []string {
	var roots []string
	add := func(raw string) {
		raw = strings.Trim(strings.TrimSpace(raw), `"`)
		if raw == "" || !filepath.IsAbs(raw) {
			return
		}
		roots = append(roots, filepath.Clean(raw))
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
				location, _, locationErr := entry.GetStringValue("InstallLocation")
				_ = entry.Close()
				display = strings.TrimSpace(display)
				if displayErr != nil || locationErr != nil ||
					(display != "Antigravity" && !strings.HasPrefix(display, "Antigravity (")) {
					continue
				}
				add(location)
			}
		}
	}

	for _, name := range []string{"LOCALAPPDATA", "ProgramFiles", "ProgramFiles(x86)"} {
		base := os.Getenv(name)
		if base == "" {
			continue
		}
		if name == "LOCALAPPDATA" {
			add(filepath.Join(base, "Programs", "Antigravity"))
		} else {
			add(filepath.Join(base, "Antigravity"))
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
