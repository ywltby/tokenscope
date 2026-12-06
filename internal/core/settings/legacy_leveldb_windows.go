//go:build windows

package settings

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsLegacyLevelDBSnapshot struct {
	directories []windows.Handle
	files       []*os.File
}

func openLegacyLevelDBSnapshot(dir string) (legacyLevelDBSnapshot, error) {
	volume := filepath.VolumeName(dir)
	if len(volume) != 2 || volume[1] != ':' ||
		!((volume[0] >= 'A' && volume[0] <= 'Z') || (volume[0] >= 'a' && volume[0] <= 'z')) ||
		filepath.Clean(dir) != dir || !filepath.IsAbs(dir) || len(dir) <= len(volume)+1 {
		return nil, errors.New("legacy WebView2 location must be an ordinary absolute drive path")
	}
	rootPath := volume + `\`
	rootName, err := windows.UTF16PtrFromString(rootPath)
	if err != nil {
		return nil, err
	}
	switch windows.GetDriveType(rootName) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE:
	default:
		return nil, errors.New("legacy WebView2 location is not on a local drive")
	}
	h, err := windows.CreateFile(rootName, windows.FILE_TRAVERSE|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	s := &windowsLegacyLevelDBSnapshot{directories: []windows.Handle{h}}
	if err := checkLegacyWinHandle(h, true); err != nil {
		s.close()
		return nil, err
	}
	var final [16]uint16
	n, err := windows.GetFinalPathNameByHandle(h, &final[0], uint32(len(final)), 0)
	if err != nil || n >= uint32(len(final)) || !strings.EqualFold(windows.UTF16ToString(final[:n]), `\\?\`+rootPath) {
		s.close()
		return nil, errors.New("legacy WebView2 drive root resolves through a DOS alias")
	}
	parts := strings.Split(dir[len(rootPath):], `\`)
	for i, part := range parts {
		if !legacyWindowsComponent(part) {
			s.close()
			return nil, errors.New("invalid legacy WebView2 directory component")
		}
		access := uint32(windows.FILE_TRAVERSE | windows.FILE_READ_ATTRIBUTES)
		if i == len(parts)-1 {
			access |= windows.FILE_LIST_DIRECTORY
		}
		next, err := legacyOpenRelativeWin(s.directory(), part, access, true)
		if err != nil {
			s.close()
			return nil, err
		}
		s.directories = append(s.directories, next)
	}
	return s, nil
}

func (s *windowsLegacyLevelDBSnapshot) directory() windows.Handle {
	return s.directories[len(s.directories)-1]
}

func (s *windowsLegacyLevelDBSnapshot) names() ([]string, error) {
	// The duplicate is the same kernel file object, so enumeration cannot
	// resolve a different path. A fresh os.File restarts the directory search.
	self := windows.CurrentProcess()
	var duplicate windows.Handle
	if err := windows.DuplicateHandle(self, s.directory(), self, &duplicate, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, fmt.Errorf("duplicate pinned legacy directory handle: %w", err)
	}
	f := os.NewFile(uintptr(duplicate), "pinned legacy LevelDB directory")
	defer f.Close()
	return f.Readdirnames(-1)
}

func (s *windowsLegacyLevelDBSnapshot) open(name string) (*os.File, error) {
	if !legacyWindowsComponent(name) {
		return nil, errors.New("invalid legacy LevelDB filename")
	}
	h, err := legacyOpenRelativeWin(s.directory(), name, windows.FILE_READ_DATA|windows.FILE_READ_ATTRIBUTES, false)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), name)
	s.files = append(s.files, f)
	return f, nil
}

func (s *windowsLegacyLevelDBSnapshot) close() {
	for i := len(s.files) - 1; i >= 0; i-- {
		_ = s.files[i].Close()
	}
	for i := len(s.directories) - 1; i >= 0; i-- {
		_ = windows.CloseHandle(s.directories[i])
	}
}

func legacyWindowsComponent(part string) bool {
	if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `/\:<>"|?*`) ||
		strings.TrimRight(part, ". ") != part {
		return false
	}
	for _, r := range part {
		if r < 0x20 {
			return false
		}
	}
	return true
}

func legacyOpenRelativeWin(parent windows.Handle, name string, access uint32, dir bool) (windows.Handle, error) {
	path, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	oa := windows.OBJECT_ATTRIBUTES{
		RootDirectory: parent,
		ObjectName:    path,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	oa.Length = uint32(unsafe.Sizeof(oa))
	share := uint32(windows.FILE_SHARE_READ)
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if dir {
		// Open the directory read-only, but don't deny unrelated writes by
		// other parties. Absence of FILE_SHARE_DELETE pins the identity.
		options |= windows.FILE_DIRECTORY_FILE
		share |= windows.FILE_SHARE_WRITE
	} else {
		options |= windows.FILE_NON_DIRECTORY_FILE
	}
	var handle windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, access|windows.SYNCHRONIZE, &oa, &iosb, nil, 0,
		share, windows.FILE_OPEN, options, 0, 0)
	if err != nil {
		if errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) || errors.Is(err, windows.STATUS_OBJECT_PATH_NOT_FOUND) {
			err = fs.ErrNotExist
		}
		return windows.InvalidHandle, fmt.Errorf("open legacy component %q: %w", name, err)
	}
	if err := checkLegacyWinHandle(handle, dir); err != nil {
		_ = windows.CloseHandle(handle)
		return windows.InvalidHandle, fmt.Errorf("validate legacy component %q: %w", name, err)
	}
	return handle, nil
}

func checkLegacyWinHandle(h windows.Handle, dir bool) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("legacy WebView2 route contains a reparse point")
	}
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if isDir != dir {
		return errors.New("unexpected legacy WebView2 filesystem object")
	}
	if !isDir && info.NumberOfLinks != 1 {
		return errors.New("legacy LevelDB cannot read a hard-linked file")
	}
	return nil
}
