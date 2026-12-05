//go:build unix

package discovery

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func init() {
	validateScopedInput = func(_ *os.Root, f *os.File, before fs.FileInfo, name string) error {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || !os.SameFile(before, info) {
			return fmt.Errorf("acceptance input changed while opening %q", name)
		}
		attr, ok := info.Sys().(*syscall.Stat_t)
		if !ok || attr.Nlink != 1 {
			return fmt.Errorf("acceptance source file is hard-linked: %q", name)
		}
		return nil
	}
}
