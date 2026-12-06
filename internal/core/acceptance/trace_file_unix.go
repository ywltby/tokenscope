//go:build acceptance && unix

package acceptance

import (
	"errors"
	"os"
	"syscall"
)

func openTraceFile(path string, writing bool) (*os.File, error) {
	flags := os.O_RDONLY | syscall.O_NOFOLLOW
	if writing {
		flags = os.O_APPEND | os.O_CREATE | os.O_WRONLY | syscall.O_NOFOLLOW
	}
	file, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(err, file.Close(), errors.New("trace requires an ordinary file"))
	}
	if err := requireSingleLink(path, info); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}
