//go:build windows

package antigravity

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func openOrdinaryTranscript(path string) (*os.File, error) {
	if len(path) >= 248 && !strings.HasPrefix(path, "\\\\?\\") {
		if tail, ok := strings.CutPrefix(path, "\\\\"); ok {
			path = "\\\\?\\UNC\\" + tail
		} else {
			path = "\\\\?\\" + path
		}
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open transcript without following a link", Path: path, Err: err}
	}
	var info windows.ByHandleFileInformation
	kind, err := windows.GetFileType(h)
	if err == nil {
		err = windows.GetFileInformationByHandle(h, &info)
	}
	if err == nil && (kind != windows.FILE_TYPE_DISK || info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0) {
		err = fmt.Errorf("not an ordinary transcript: %s", path)
	}
	if err != nil {
		return nil, errors.Join(err, windows.CloseHandle(h))
	}
	return os.NewFile(uintptr(h), path), nil
}
