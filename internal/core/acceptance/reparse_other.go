//go:build unix

package acceptance

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func authoritativeHome() (string, error)         { return os.UserHomeDir() }
func volumeIdentity(path string) (string, error) { return path, nil }

func reparsePoint(info fs.FileInfo) bool {
	return info.Mode()&fs.ModeSymlink != 0
}

func boundSocket(info fs.FileInfo) bool { return info.Mode().Type() == fs.ModeSocket }

func requireSingleLink(path string, info fs.FileInfo) error {
	attr, ok := info.Sys().(*syscall.Stat_t)
	if !ok || attr.Nlink != 1 {
		return fmt.Errorf("not an ordinary single-link file: %s", path)
	}
	return nil
}
