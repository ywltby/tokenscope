package discovery

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func init() {
	openAcceptanceRoot = openWindowsAcceptanceRoot
	canonicalLedgerPath = canonicalWindowsLedgerPath
	scopedReparse = windowsScopedReparse
	validScopedComponent = windowsScopedComponent
	sameScopedComponent = strings.EqualFold
	finishScopedEntry = finishWindowsScopedEntry
	validateScopedInput = validateWindowsScopedInput
}

// filepath.EvalSymlinks does not follow a junction that os.Lstat represents
// as ModeIrregular. A regular Win32 open follows it explicitly, then queries
// the handle's actual name (matching Rust's Windows canonicalization).
func canonicalWindowsLedgerPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	path = filepath.Clean(path)
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if tail, ok := strings.CutPrefix(path, `\\`); ok {
			path = `\\?\UNC\` + tail
		} else {
			path = `\\?\` + path
		}
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	return scopedWindowsName(h)
}

func windowsScopedReparse(info fs.FileInfo) bool {
	attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return info.Mode()&os.ModeSymlink != 0 || !ok || attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func windowsScopedComponent(name string) bool {
	if !filepath.IsLocal(name) || strings.ContainsAny(name, `/\:<>"|?*`) || strings.TrimRight(name, ". ") != name {
		return false
	}
	for _, r := range name {
		if r < 0x20 {
			return false
		}
	}
	return true
}

func openWindowsAcceptanceRoot(path string) (*os.Root, func(), error) {
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' {
		return nil, nil, fmt.Errorf("acceptance root is not on an ordinary drive: %q", path)
	}
	drive := volume + `\`
	name, err := windows.UTF16PtrFromString(drive)
	if err != nil {
		return nil, nil, err
	}
	switch windows.GetDriveType(name) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE:
	default:
		return nil, nil, fmt.Errorf("acceptance root is not on a local drive: %q", path)
	}

	h, err := windows.CreateFile(name, windows.FILE_TRAVERSE|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, nil, err
	}
	pins := []windows.Handle{h}
	closePins := func() {
		for i := len(pins) - 1; i >= 0; i-- {
			_ = windows.CloseHandle(pins[i])
		}
	}
	ok := false
	defer func() {
		if !ok {
			closePins()
		}
	}()
	if err := ordinaryScopedDirectory(h); err != nil {
		return nil, nil, err
	}
	if real, err := scopedWindowsName(h); err != nil || !strings.EqualFold(real, drive) {
		return nil, nil, fmt.Errorf("acceptance drive is redirected: %q", drive)
	}
	parts := splitLedgerPath(path[len(drive):])
	for i, part := range parts {
		if !windowsScopedComponent(part) {
			return nil, nil, fmt.Errorf("invalid acceptance root component: %q", part)
		}
		h, err = openScopedRootChild(h, part, i == len(parts)-1)
		if err != nil {
			if err == windows.STATUS_OBJECT_NAME_NOT_FOUND || err == windows.STATUS_OBJECT_PATH_NOT_FOUND {
				err = fs.ErrNotExist
			}
			return nil, nil, &os.PathError{Op: "pin acceptance root component", Path: part, Err: err}
		}
		pins = append(pins, h)
		if err := ordinaryScopedDirectory(h); err != nil {
			return nil, nil, err
		}
	}
	if real, err := scopedWindowsName(h); err != nil || !strings.EqualFold(real, path) {
		return nil, nil, fmt.Errorf("acceptance root name is redirected: %q", path)
	}
	// Every ancestor is pinned without delete sharing. The last directory is
	// also pinned without write sharing, so even an empty root cannot acquire
	// a reparse tag between validation and the standard library's root open.
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, nil, err
	}
	ok = true
	return root, func() {
		_ = root.Close()
		closePins()
	}, nil
}

func openScopedRootChild(parent windows.Handle, name string, last bool) (windows.Handle, error) {
	objectName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: parent,
		ObjectName:    objectName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	share := uint32(windows.FILE_SHARE_READ)
	if !last {
		share |= windows.FILE_SHARE_WRITE
	}
	var h windows.Handle
	err = windows.NtCreateFile(&h, windows.FILE_TRAVERSE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		&attrs, &windows.IO_STATUS_BLOCK{}, nil, 0, share, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	return h, err
}

func ordinaryScopedDirectory(h windows.Handle) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != windows.FILE_ATTRIBUTE_DIRECTORY {
		return fmt.Errorf("acceptance root traverses a reparse point or non-directory")
	}
	return nil
}

func finishWindowsScopedEntry(root *os.Root, relative string, before fs.FileInfo, enumerate bool, out *scopedEntry) error {
	if enumerate && !out.dir || !out.dir && !out.regular {
		return &os.PathError{Op: "resolve", Path: out.path, Err: fs.ErrInvalid}
	}
	f, err := root.Open(relative)
	if err != nil {
		return err
	}
	defer f.Close()
	real, err := inspectWindowsScopedFile(root, f, before, out.path)
	if err != nil {
		return err
	}
	out.path = real
	if enumerate {
		out.entries, err = f.ReadDir(-1)
	}
	return err
}

func validateWindowsScopedInput(root *os.Root, f *os.File, before fs.FileInfo, name string) error {
	_, err := inspectWindowsScopedFile(root, f, before, name)
	return err
}

func inspectWindowsScopedFile(root *os.Root, f *os.File, before fs.FileInfo, name string) (string, error) {
	after, err := f.Stat()
	if err != nil {
		return "", err
	}
	if before.IsDir() != after.IsDir() || !after.IsDir() && !after.Mode().IsRegular() ||
		!os.SameFile(before, after) || windowsScopedReparse(after) {
		return "", fmt.Errorf("acceptance path changed while resolving %q", name)
	}
	handle := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return "", err
	}
	if !after.IsDir() && info.NumberOfLinks != 1 {
		return "", fmt.Errorf("acceptance source file is hard-linked: %q", name)
	}
	real, err := scopedWindowsName(handle)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(root.Name(), real); err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: %q", errAcceptanceEscape, real)
	}
	return real, nil
}

func scopedWindowsName(h windows.Handle) (string, error) {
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
