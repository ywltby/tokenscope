//go:build !windows

package fsutil

import "os"

func replaceFile(source, target string) error { return os.Rename(source, target) }

// InspectNoFollow returns the portable subset of path information.
func InspectNoFollow(path string) (PathInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return PathInfo{}, err
	}
	return PathInfo{
		IsDir:    info.IsDir(),
		Reparse:  info.Mode()&os.ModeSymlink != 0,
		Size:     uint64(info.Size()),
		Modified: info.ModTime().UTC(),
	}, nil
}
