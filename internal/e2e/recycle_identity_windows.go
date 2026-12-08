//go:build windows

package e2e

import (
	"fmt"
	"math/big"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

func captureDirectoryIdentity(path string) (directoryIdentity, error) {
	var result directoryIdentity
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return result, err
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES|windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return result, err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err != nil {
		return result, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return result, fmt.Errorf("not an ordinary fixture directory: %s", path)
	}
	var id struct {
		Volume uint64
		ID     [16]byte
	}
	if err = windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))); err != nil {
		return result, err
	}
	for i := 0; i < len(id.ID)/2; i++ {
		id.ID[i], id.ID[len(id.ID)-1-i] = id.ID[len(id.ID)-1-i], id.ID[i]
	}
	result = directoryIdentity{strconv.FormatUint(id.Volume, 10), new(big.Int).SetBytes(id.ID[:]).String(), strconv.FormatInt(info.CreationTime.Nanoseconds(), 10)}
	return result, nil
}
