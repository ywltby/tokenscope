package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows/registry"
)

func privacyRegistrySnapshot() (string, error) {
	// Read only the two settings this app owns. Keep raw commands and
	// other installed applications out of the evidence.
	h := sha256.New()
	for _, branch := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		for _, location := range []struct {
			key    string
			binary bool
		}{
			{`Software\Microsoft\Windows\CurrentVersion\Run`, false},
			{`Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`, true},
		} {
			key, err := registry.OpenKey(branch, location.key, registry.QUERY_VALUE)
			if errors.Is(err, registry.ErrNotExist) {
				fmt.Fprintf(h, "%d:%s:missing\n", branch, location.key)
				continue
			}
			if err != nil {
				return "", fmt.Errorf("read-only startup registry snapshot: %w", err)
			}
			for _, name := range []string{"TokenScope", "io.github.ywltby.tokenscope"} {
				var raw []byte
				var kind uint32
				if location.binary {
					raw, kind, err = key.GetBinaryValue(name)
				} else {
					var command string
					command, kind, err = key.GetStringValue(name)
					raw = []byte(command)
				}
				switch {
				case errors.Is(err, registry.ErrNotExist):
					fmt.Fprintf(h, "%d:%s:%s:missing\n", branch, location.key, name)
				case err != nil:
					_ = key.Close()
					return "", fmt.Errorf("read-only startup value snapshot: %w", err)
				default:
					fmt.Fprintf(h, "%d:%s:%s:%d:%x\n", branch, location.key, name, kind, raw)
				}
			}
			if err := key.Close(); err != nil {
				return "", err
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func privacyMakeJunction(c *Case, link, target string) error {
	expectedLink, expectedTarget := filepath.Join(c.Root, "webview"), privacyHostWebView(c.LocalAppData)
	if link != expectedLink || target != expectedTarget || !filepath.IsAbs(link) || !filepath.IsAbs(target) ||
		strings.ContainsAny(link+target, "\"\x00\r\n%&|<>^") {
		return errors.New("junction is outside the synthetic privacy fixture")
	}
	if _, err := os.Lstat(link); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("legacy fixture junction source must not exist: %v", err)
	}
	if _, err := os.Stat(privacyLegacyDB(target)); err != nil {
		return err
	}
	cmd := exec.CommandContext(c.Ctx, "cmd.exe", "/D", "/C", "mklink", "/J", link, target)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("create synthetic legacy profile junction: %w: %q", err, out)
	}
	return nil
}

func privacyIsReparse(info fs.FileInfo) bool {
	attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || attr.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
