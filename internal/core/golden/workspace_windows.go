package golden

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// writeFixtureJunction receives only paths from a fully validated manifest.
// Verify the reparse data on the exact opened entry without following it.
func writeFixtureJunction(link, target string) error {
	substitute, err := windows.UTF16FromString(`\??\` + target)
	if err != nil {
		return err
	}
	display, err := windows.UTF16FromString(target)
	if err != nil {
		return err
	}
	const pathOffset = 16
	bufferSize := pathOffset + 2*(len(substitute)+len(display))
	if bufferSize > windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE {
		return errors.New("fixture junction reparse path is too long")
	}
	buf := make([]byte, bufferSize)
	binary.LittleEndian.PutUint32(buf[0:4], windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(buf[4:6], uint16(bufferSize-8))
	// SubstituteNameOffset is zero. Name lengths exclude their NULs.
	binary.LittleEndian.PutUint16(buf[10:12], uint16(2*(len(substitute)-1)))
	binary.LittleEndian.PutUint16(buf[12:14], uint16(2*len(substitute)))
	binary.LittleEndian.PutUint16(buf[14:16], uint16(2*(len(display)-1)))
	i := pathOffset
	for _, text := range [][]uint16{substitute, display} {
		for _, unit := range text {
			binary.LittleEndian.PutUint16(buf[i:i+2], unit)
			i += 2
		}
	}

	name, err := windows.UTF16PtrFromString(`\\?\` + link)
	if err != nil {
		return err
	}
	if err := os.Mkdir(link, 0700); err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != windows.FILE_ATTRIBUTE_DIRECTORY {
		return errors.New("fresh synthetic junction placeholder is no longer an ordinary directory")
	}
	var returned uint32
	if err = windows.DeviceIoControl(handle, windows.FSCTL_SET_REPARSE_POINT, &buf[0], uint32(len(buf)), nil, 0, &returned, nil); err != nil {
		return err
	}
	actual := make([]byte, windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE)
	if err = windows.DeviceIoControl(handle, windows.FSCTL_GET_REPARSE_POINT, nil, 0, &actual[0], uint32(len(actual)), &returned, nil); err != nil {
		return err
	}
	if returned != uint32(len(buf)) || !bytes.Equal(buf, actual[:returned]) {
		return errors.New("synthetic junction does not have exactly the approved reparse data")
	}
	return nil
}
