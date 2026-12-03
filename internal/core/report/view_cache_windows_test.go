//go:build windows

package report

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestViewCacheFailedAtomicReplaceKeepsPreviousBytes(t *testing.T) {
	temp := testutil.RecycledTempDir(t)
	path := ViewCachePath(temp)
	if err := SaveViewCache(path, json.RawMessage("{\"v\":31,\"saved_at\":\"first\"}"), temp); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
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

	if err := SaveViewCache(path, json.RawMessage("{\"v\":31,\"saved_at\":\"second\"}"), temp); err == nil {
		t.Fatal("snapshot replaced a target that refuses delete sharing")
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("failed replacement changed existing snapshot: %q, %v", after, err)
	}
	entries, err := os.ReadDir(temp)
	if err != nil || len(entries) != 1 || entries[0].Name() != "view-cache.json" {
		t.Fatalf("failed replacement left staging files: %v, %v", entries, err)
	}
}
