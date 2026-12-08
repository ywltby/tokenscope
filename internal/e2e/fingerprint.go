package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// Fingerprint reads a tree without following redirects. The evidence contains
// a digest, not the real user's files or the names inside that directory.
func Fingerprint(root string) (string, error) {
	return scanFingerprint(context.Background(), root, nil)
}

type fingerprintEntry struct {
	mode    fs.FileMode
	size    int64
	mtime   int64
	content [sha256.Size]byte
}

type fingerprintReader struct {
	ctx  context.Context
	file io.Reader
}

func (r fingerprintReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.file.Read(p)
}

// Record entries from the very same read as the original tree digest.
func scanFingerprint(ctx context.Context, root string, entries map[string]fingerprintEntry) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	h := sha256.New()
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("fingerprint root is not a plain directory")
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		// Prefer a path query over Windows enumeration's cached write time,
		// without following the entry's final link.
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		entry := fingerprintEntry{mode: info.Mode(), size: info.Size(), mtime: info.ModTime().UnixNano()}
		if runtime.GOOS == "windows" && info.IsDir() {
			// GetFileAttributesEx's size fields have no meaning for directories.
			// NTFS can report 0 or an allocation size for the same unchanged
			// directory. Keep its mode, mtime and children in the fingerprint.
			entry.size = 0
		}
		fmt.Fprintf(h, "%q|%v|%d|%d\n", rel, entry.mode, entry.size, entry.mtime)
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%q\n", target)
			entry.content = sha256.Sum256([]byte(target))
		} else if info.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			file := sha256.New()
			_, err = io.Copy(file, fingerprintReader{ctx, f})
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
			copy(entry.content[:], file.Sum(nil))
			h.Write(entry.content[:])
		}
		if entries != nil {
			entries[rel] = entry
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), ctx.Err()
}
