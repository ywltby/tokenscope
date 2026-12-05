package fsutil_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestAtomicWriteBlockedByWindowsHandleRetainsOriginal(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "settings.toml")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)

	if err := fsutil.AtomicWrite(path, []byte("replacement")); err == nil {
		t.Fatal("replacement unexpectedly succeeded while target denied delete sharing")
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "original" {
		t.Fatalf("replacement failure changed original: %q, %v", body, err)
	}
	assertDirectoryEntries(t, root, "settings.toml")
}

func TestInspectNoFollowReturnsWindowsLinkCountAndReparsePoint(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	file := filepath.Join(root, "original")
	if err := os.WriteFile(file, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := fsutil.InspectNoFollow(file)
	if err != nil || info.IsDir || info.Reparse || info.Links != 1 || info.Size != 9 || info.FileIndex == 0 || info.Modified.IsZero() {
		t.Fatalf("unexpected regular file witness: %+v, %v", info, err)
	}
	hard := filepath.Join(root, "hardlink")
	if err := os.Link(file, hard); err != nil {
		t.Fatal(err)
	}
	shared, err := fsutil.InspectNoFollow(hard)
	if err != nil || shared.Reparse || shared.Links != 2 ||
		shared.FileIndex != info.FileIndex || shared.VolumeSerial != info.VolumeSerial {
		t.Fatalf("hardlink did not identify the same file: %+v, %v; original %+v", shared, err, info)
	}
	dir := filepath.Join(root, "directory")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	directory, err := fsutil.InspectNoFollow(dir)
	if err != nil || !directory.IsDir || directory.Reparse {
		t.Fatalf("cannot inspect ordinary directory without following path: %+v, %v", directory, err)
	}
	sym := filepath.Join(root, "link")
	if err := os.Symlink(dir, sym); err != nil {
		t.Fatal(err)
	}
	linked, err := fsutil.InspectNoFollow(sym)
	if err != nil || !linked.Reparse || linked.FileIndex == directory.FileIndex {
		t.Fatalf("followed link instead of inspecting reparse point: %+v, %v", linked, err)
	}
}
