package settings_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"golang.org/x/sys/windows"
)

func TestPortMigrationSaveFailureKeepsOriginalBytesUnchanged(t *testing.T) {
	f := newSourceMigrationFixture(t)
	original := "price_auto_sync = false\n" + sourceMigrationText("claude", filepath.Join(f.root, "prior"), false)
	f.write(t, original)
	name, err := windows.UTF16PtrFromString(f.path)
	if err != nil {
		t.Fatal(err)
	}
	// Reads succeed, but replacement requires delete sharing.
	guard, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, migrateErr := settings.MigrateSourcePathsWith(f.path, f.context)
	if err := windows.CloseHandle(guard); err != nil {
		t.Fatal(err)
	}
	if migrateErr == nil || !strings.Contains(migrateErr.Error(), "写设置失败") || got.Changed || f.body(t) != original {
		t.Fatalf("target locked: got=%+v err=%v", got, migrateErr)
	}
	after := f.load(t)
	if after.PriceAutoSync || !after.SourceConfig(model.ClaudeCode).LegacyFormat {
		t.Fatalf("failed replacement expanded scope or discarded other data: %+v", after)
	}
	if retried := f.migrate(t); !retried.Changed || len(retried.Converted) != 1 {
		t.Fatalf("manual retry did not migrate: %+v", retried)
	}
}
