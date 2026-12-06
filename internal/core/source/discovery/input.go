package discovery

import (
	"errors"
	"io/fs"
	"os"
)

// OpenAcceptanceInput returns a read-only regular-file descriptor verified
// underneath the acceptance root. The actual readable descriptor is checked
// and then returned, so parsing does not reopen an unchecked pathname.
func OpenAcceptanceInput(path, acceptanceRoot string) (*os.File, error) {
	scope, err := newAcceptanceScope(acceptanceRoot)
	if err != nil {
		return nil, err
	}
	var input *os.File
	_, err = scope.visitEntry(path, func(root *os.Root, relative string, before fs.FileInfo, entry *scopedEntry) error {
		if !entry.regular {
			return &os.PathError{Op: "open acceptance input", Path: path, Err: fs.ErrInvalid}
		}
		f, err := root.Open(relative)
		if err != nil {
			return err
		}
		if err := validateScopedInput(root, f, before, entry.path); err != nil {
			_ = f.Close()
			return err
		}
		input = f
		return nil
	})
	return input, err
}

var validateScopedInput = func(_ *os.Root, _ *os.File, _ fs.FileInfo, _ string) error {
	return errors.New("cannot establish the acceptance input's link identity on this platform")
}
