package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

func replaceFile(source, target string) error {
	from, err := winPath(source)
	if err != nil {
		return err
	}
	to, err := winPath(target)
	if err != nil {
		return err
	}
	// Same directory and no COPY_ALLOWED flag: replacement is a single
	// rename, never a copy/truncate followed by a cleanup of the original.
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// InspectNoFollow queries the final path component using one Win32 handle.
// Callers walking an untrusted tree must validate its directory components
// separately, since Windows may resolve intermediate reparse points.
func InspectNoFollow(path string) (PathInfo, error) {
	name, err := winPath(path)
	if err != nil {
		return PathInfo{}, err
	}
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return PathInfo{}, &os.PathError{Op: "open no-follow", Path: path, Err: err}
	}
	defer windows.CloseHandle(handle)

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return PathInfo{}, &os.PathError{Op: "inspect no-follow", Path: path, Err: err}
	}
	return PathInfo{
		IsDir:        info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0,
		Reparse:      info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0,
		Links:        info.NumberOfLinks,
		Attributes:   info.FileAttributes,
		VolumeSerial: info.VolumeSerialNumber,
		FileIndex:    uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
		Size:         uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow),
		Modified:     time.Unix(0, info.LastWriteTime.Nanoseconds()).UTC(),
	}, nil
}

func winPath(path string) (*uint16, error) {
	if path == "" {
		return nil, &os.PathError{Op: "normalize Windows path", Path: path, Err: os.ErrInvalid}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// The Go file API supports long paths. Match it when calling Win32
	// directly rather than failing to replace or inspect an already-open file.
	if len(abs) >= 248 && !strings.HasPrefix(abs, `\\?\`) && !strings.HasPrefix(abs, `\\.\`) {
		if path, ok := strings.CutPrefix(abs, `\\`); ok {
			abs = `\\?\UNC\` + path
		} else {
			abs = `\\?\` + abs
		}
	}
	return windows.UTF16PtrFromString(abs)
}

// CanonicalPath resolves the target using a read-attributes handle, including junctions.
func CanonicalPath(path string) (string, error) {
	name, err := winPath(path)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	return FinalPathByHandle(handle)
}

// FinalPathByHandle returns the DOS or UNC path of an open handle.
func FinalPathByHandle(h windows.Handle) (string, error) {
	buf := make([]uint16, 260)
	for {
		count, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if int(count) >= len(buf) {
			buf = make([]uint16, int(count)+1)
			continue
		}
		raw := windows.UTF16ToString(buf[:count])
		if path, ok := strings.CutPrefix(raw, `\\?\UNC\`); ok {
			return `\\` + path, nil
		}
		if path, ok := strings.CutPrefix(raw, `\\?\`); ok {
			return path, nil
		}
		return "", fmt.Errorf("cannot establish a canonical Windows path: %q", raw)
	}
}
