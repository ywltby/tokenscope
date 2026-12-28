package installerconsent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestRetryAfterSettingsReplacementIsDenied(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	const old = "privacy_policy_accepted = false\ntimezone = 'UTC'\n"
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	session, err := Review(path, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	blocked := session.Commit()
	windows.CloseHandle(h)
	if data, err := os.ReadFile(path); blocked == nil || err != nil || string(data) != old {
		t.Fatalf("locked commit: %v, file: %q, %v", blocked, data, err)
	}
	if err := session.Commit(); err != nil {
		t.Fatal(err)
	}
	if state, err := settings.ReadConsent(path); err != nil || state != settings.ConsentGranted {
		t.Fatal(state, err)
	}
}
