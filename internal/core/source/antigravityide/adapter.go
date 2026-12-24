package antigravityide

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"google.golang.org/protobuf/encoding/protowire"
)

// Inventory contains no file names, field values, paths or message bytes.
// Wire only means a syntactically complete outer protobuf, not a supported IDE.
type Inventory struct {
	Files, Wire, IDMatches, Gzip, Zstd, Opaque, Empty, Skipped int
}

var errUnsafe = errors.New("IDE input unavailable or unstable")

// SessionName validates the conversation file name shared by discovery and
// collection. It returns the cascade identifier, or "" for an out-of-scope name.
func SessionName(name string) string { return sessionName(name) }

func sessionName(name string) string {
	id, ok := strings.CutSuffix(name, ".pb")
	if !ok || !validID(id) || !filepath.IsLocal(name) {
		return ""
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return ""
		}
	}
	return id
}

func ordinaryDir(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.HasPrefix(path, `\\`) {
		return errUnsafe
	}
	for {
		info, err := fsutil.InspectNoFollow(path)
		if err != nil || info.Reparse || !info.IsDir {
			return errUnsafe
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

// WithStableFile pins an ordinary local file, keeps only one bounded copy in
// memory, and rechecks its contents and identity before returning success.
// visit must stage, never publish, its result until this call succeeds.
func WithStableFile(ctx context.Context, path string, limit int64, visit func([]byte) error) error {
	return withStableInput(ctx, path, limit, func(file *os.File, size int64) error {
		data, digest, err := readBytes(file, size)
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = visit(data); err != nil {
			return err
		}
		if sha256.Sum256(data) != digest {
			return errUnsafe
		}
		return verifyAfterVisit(ctx, file, size, digest)
	})
}

// ReadConversation compares the saved content digest even when timestamps
// match. A cache hit reads one stream, with no session-sized allocation.
// A miss decodes the same bytes used for the new fingerprint and verifies
// the original file again before publishing anything.
func ReadConversation(ctx context.Context, path, cached string, visit func([]byte) error) (string, bool, error) {
	var digest string
	var hit bool
	err := withStableInput(ctx, path, MaxFileBytes, func(file *os.File, size int64) error {
		if cached != "" {
			first, err := streamHash(ctx, file, size)
			if err != nil {
				return err
			}
			digest = hex.EncodeToString(first)
			if digest == cached {
				hit = true
				return nil
			}
			if _, err = file.Seek(0, io.SeekStart); err != nil {
				return errUnsafe
			}
		}
		data, sum, err := readBytes(file, size)
		if err != nil {
			return err
		}
		current := hex.EncodeToString(sum[:])
		if digest != "" && current != digest {
			return errUnsafe
		}
		digest = current
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = visit(data); err != nil {
			return err
		}
		return verifyAfterVisit(ctx, file, size, sum)
	})
	if err != nil {
		return "", false, err
	}
	return digest, hit, nil
}

func readBytes(file *os.File, size int64) ([]byte, [sha256.Size]byte, error) {
	data := make([]byte, size)
	if _, err := io.ReadFull(file, data); err != nil {
		return nil, [sha256.Size]byte{}, errUnsafe
	}
	return data, sha256.Sum256(data), nil
}

func streamHash(ctx context.Context, file *os.File, size int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(file, size+1)); err != nil || n != size {
		return nil, errUnsafe
	}
	return h.Sum(nil), ctx.Err()
}

func verifyAfterVisit(ctx context.Context, file *os.File, size int64, digest [sha256.Size]byte) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return errUnsafe
	}
	check, err := streamHash(ctx, file, size)
	if err != nil {
		return err
	}
	if !bytes.Equal(digest[:], check) {
		return errUnsafe
	}
	return nil
}

func withStableInput(ctx context.Context, path string, limit int64, read func(*os.File, int64) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, name := filepath.Split(path)
	dir = filepath.Clean(dir)
	if filepath.Join(dir, name) != path || !filepath.IsLocal(name) || ordinaryDir(dir) != nil {
		return errUnsafe
	}
	before, err := fsutil.InspectNoFollow(path)
	if err != nil || before.IsDir || before.Reparse || before.Links > 1 {
		return errUnsafe
	}
	if limit < 0 || before.Size > uint64(limit) {
		return errLimit
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errUnsafe
	}
	defer root.Close()
	file, err := root.Open(name)
	if err != nil {
		return errUnsafe
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != int64(before.Size) {
		return errUnsafe
	}
	current, err := root.Lstat(name)
	if err != nil || !os.SameFile(fi, current) || !current.Mode().IsRegular() {
		return errUnsafe
	}
	if err = read(file, fi.Size()); err != nil {
		return err
	}
	after, err := fsutil.InspectNoFollow(path)
	if err != nil || before != after || ordinaryDir(dir) != nil {
		return errUnsafe
	}
	end, err := os.Lstat(path)
	if err != nil || !os.SameFile(fi, end) || !fi.ModTime().Equal(end.ModTime()) {
		return errUnsafe
	}
	return ctx.Err()
}

// Inspect is an opt-in research check. It never recursively opens other IDE
// directories, executes an installed binary, or treats wire tags as usage.
func Inspect(ctx context.Context, dir string) (Inventory, error) {
	var inv Inventory
	if filepath.Base(dir) != "conversations" || ordinaryDir(dir) != nil {
		return inv, errUnsafe
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	d, err := os.Open(dir)
	if err != nil {
		return inv, errUnsafe
	}
	defer d.Close()
	entries, err := d.ReadDir(10001)
	if err != nil && !errors.Is(err, io.EOF) {
		return inv, errUnsafe
	}
	if len(entries) > 10000 {
		return inv, errLimit
	}
	for _, e := range entries {
		if err = ctx.Err(); err != nil {
			return Inventory{}, err
		}
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".pb") {
			continue
		}
		id := sessionName(e.Name())
		if id == "" || !e.Type().IsRegular() {
			inv.Skipped++
			continue
		}
		err = WithStableFile(ctx, filepath.Join(dir, e.Name()), 256<<20, func(b []byte) error {
			inv.Files++
			switch {
			case len(b) == 0:
				inv.Empty++
			case bytes.HasPrefix(b, []byte{0x1f, 0x8b, 8}):
				inv.Gzip++
			case bytes.HasPrefix(b, []byte{0x28, 0xb5, 0x2f, 0xfd}):
				inv.Zstd++
			default:
				wire, matched := wireShape(b, id)
				if wire {
					inv.Wire++
					if matched {
						inv.IDMatches++
					}
				} else {
					inv.Opaque++
				}
			}
			return nil
		})
		if err != nil {
			return Inventory{}, err
		}
	}
	return inv, ctx.Err()
}

func wireShape(b []byte, id string) (bool, bool) {
	matched := false
	for n := 0; len(b) > 0; n++ {
		num, kind, size := protowire.ConsumeTag(b)
		if size < 0 || !num.IsValid() || n >= 1000000 || kind == protowire.StartGroupType || kind == protowire.EndGroupType {
			return false, false
		}
		b = b[size:]
		size = protowire.ConsumeFieldValue(num, kind, b)
		if size < 0 {
			return false, false
		}
		if kind == protowire.BytesType {
			field, _ := protowire.ConsumeBytes(b)
			if bytes.Equal(field, []byte(id)) {
				matched = true
			}
		}
		b = b[size:]
	}
	return true, matched
}
