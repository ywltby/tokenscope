package discovery

import (
	"errors"
	"io/fs"
	"os"
)

// OpenScopedRoot opens the verified acceptance root and pins its ancestors
// while the caller resolves child directories. release closes the root too.
func OpenScopedRoot(path string) (root *os.Root, release func(), err error) {
	scope, err := newAcceptanceScope(path)
	if err != nil {
		return nil, nil, err
	}
	return openAcceptanceRoot(scope.root)
}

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
		var openErr error
		input, openErr = OpenScopedRegularFile(root, relative, before, entry.path)
		return openErr
	})
	return input, err
}

// OpenScopedRegularFile opens a regular file through a pinned directory and
// verifies the descriptor's identity and link count before its first read.
func OpenScopedRegularFile(root *os.Root, relative string, before fs.FileInfo, name string) (*os.File, error) {
	if !before.Mode().IsRegular() {
		return nil, &os.PathError{Op: "open scoped file", Path: name, Err: fs.ErrInvalid}
	}
	f, err := root.Open(relative)
	if err != nil {
		return nil, err
	}
	if err := validateScopedInput(root, f, before, name); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

var validateScopedInput = func(_ *os.Root, _ *os.File, _ fs.FileInfo, _ string) error {
	return errors.New("cannot establish the acceptance input's link identity on this platform")
}
