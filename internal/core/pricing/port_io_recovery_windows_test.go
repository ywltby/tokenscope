//go:build windows

package pricing

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

// pricing_read_recovery.rs:297. A real handle with a zero share mask makes
// the production reader fail, while metadata and bytes remain unchanged.
func TestPortPricingWindowsRealShareConflictRecovers(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	file := filepath.Join(root, "pricing.toml")
	const raw = "[[model]]\nprefix='m'\ninput=2.0\noutput=1.0\n"
	portWritePriceFile(t, file, raw)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	path, err := windows.UTF16PtrFromString(file)
	if err != nil {
		t.Fatal(err)
	}
	// Do not write through the handle. Request write access so backup-style
	// reads also return a sharing violation when launched by Git on Windows.
	held, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if held != windows.InvalidHandle {
			_ = windows.CloseHandle(held)
		}
	}()
	if _, err := os.ReadFile(file); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("synthetic price-file hold is not exclusive: %v", err)
	}
	index := filepath.Join(root, "pricing-index.json")
	var loader Loader
	paths := SourcePaths{External: file}
	failed := loader.LoadCached(paths, index)
	if failed.CacheHit || failed.Cacheable || failed.ExternalHealth.Health != SourceReadFailed || failed.Pricing.ExternalCount() != 0 ||
		!slices.ContainsFunc(failed.Warnings(), func(w string) bool { return strings.Contains(w, "读取失败") && strings.Contains(w, file) }) {
		t.Fatalf("held synthetic source was not explicitly degraded: %+v", failed)
	}
	if _, err := os.Stat(index); !os.IsNotExist(err) {
		t.Fatalf("failure published index: %v", err)
	}
	if err := windows.CloseHandle(held); err != nil {
		t.Fatal(err)
	}
	held = windows.InvalidHandle
	recovered := loader.LoadCached(paths, index)
	if recovered.CacheHit || recovered.ExternalHealth.Health != SourceOK || recovered.Pricing.ExternalCount() != 1 || len(recovered.Warnings()) != 0 {
		t.Fatalf("release did not restore healthy source: %+v", recovered)
	}
	if _, err := os.Stat(index); err != nil {
		t.Fatal("recovery did not publish healthy index", err)
	}
	content, err := os.ReadFile(file)
	if err != nil || string(content) != raw {
		t.Fatal("source changed", err)
	}
	after, err := os.Stat(file)
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		t.Fatal("recovery needed a source metadata change", err)
	}
}
