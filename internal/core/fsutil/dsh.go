package fsutil

import (
	"path/filepath"
	"strings"
)

// DSHHome expands only the home shorthand supported by DeepSeek Harness.
// Callers reject any remaining relative path.
func DSHHome(home, raw string) string {
	p := strings.TrimSpace(raw)
	if home != "" && (p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\")) {
		return filepath.Join(home, strings.TrimLeft(p[1:], "/\\"))
	}
	return p
}
