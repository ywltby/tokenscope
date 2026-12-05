package acceptance

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func authoritativeHome() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_Profile, windows.KF_FLAG_DONT_VERIFY)
}

// volumeIdentity rejects DOS path aliases (including SUBST and network mapped
// drives), before the caller performs any filesystem inspection. Comparing the
// resulting device names also equates two actual letters for one local volume.
func volumeIdentity(path string) (string, error) {
	volume := filepath.VolumeName(path)
	name, err := windows.UTF16PtrFromString(volume)
	if err != nil {
		return "", err
	}
	buffer := make([]uint16, 32768)
	n, err := windows.QueryDosDevice(name, &buffer[0], uint32(len(buffer)))
	if err != nil {
		return "", err
	}
	// QueryDosDevice reports mappings in a multi-string with the active
	// mapping first. Do not accept historical mappings that follow it.
	target := windows.UTF16ToString(buffer[:n])
	if !isLocalVolumeTarget(target) {
		return "", errors.New("DOS volume aliases and mapped network drives are not allowed")
	}
	return target + path[len(volume):], nil
}

func isLocalVolumeTarget(target string) bool {
	suffix, ok := strings.CutPrefix(strings.ToUpper(target), "\x5cDEVICE\x5cHARDDISKVOLUME")
	if !ok || suffix == "" {
		return false
	}
	for _, digit := range suffix {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

func reparsePoint(info fs.FileInfo) bool {
	attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || attr.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func boundSocket(info fs.FileInfo) bool {
	// Go's Windows os.Lstat maps the exact IO_REPARSE_TAG_AF_UNIX tag
	// to ModeSocket. Other reparse tags are not granted this exemption.
	return reparsePoint(info) && info.Mode().Type() == fs.ModeSocket
}

func requireSingleLink(path string, _ fs.FileInfo) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.NumberOfLinks != 1 ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return fmt.Errorf("not an ordinary single-link file: %s", path)
	}
	return nil
}
