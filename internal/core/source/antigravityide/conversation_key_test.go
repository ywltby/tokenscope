package antigravityide

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestConversationKeyFromInstalledLanguageServer(t *testing.T) {
	const installedKey = "0123456789abcdef0123456789abcdef"
	root := testutil.RecycledTempDir(t)
	path := conversationKeyFile(root)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	server := []byte("prefix\x00failed to get patch for repo: %s")
	server = append(server, installedKey...)
	server = append(server, []byte("Failed to generate worktree name\x00")...)
	if err := os.WriteFile(path, server, 0600); err != nil {
		t.Fatal(err)
	}

	key := installedConversationKey(t.Context(), []string{root})
	if string(key) != installedKey {
		t.Fatalf("installed key was not recovered: %q", key)
	}
	raw := synthEncryptWithKey(t, key, synthTrajectoryMessage(synthCascade, synthTrajectory, nil, nil, synthWorkspace))
	pages, err := DirectPages(WithConversationKey(t.Context(), key), synthCascade, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Read(t.Context(), synthCascade, pages); err != nil {
		t.Fatal(err)
	}
}

func TestLanguageServerKeyAnchorAlternatives(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	for name, data := range map[string][]byte{
		"before": []byte("failed to get patch for repo: %s" + key + "Failed to generate worktree name"),
		"after":  []byte("failed to get patch for repo: %s" + key + "\x00other"),
	} {
		t.Run(name, func(t *testing.T) {
			if got := string(languageServerConversationKey(data)); got != key {
				t.Fatalf("key = %q", got)
			}
		})
	}
}

func TestDirectRejectsInvalidInjectedKey(t *testing.T) {
	raw := synthEncrypt(t, synthTrajectoryMessage(synthCascade, synthTrajectory, nil, nil, synthWorkspace))
	if pages, err := DirectPages(WithConversationKey(t.Context(), []byte("short")), synthCascade, raw); err == nil || pages != nil {
		t.Fatal("invalid injected key accepted")
	}
}

func TestIDEVersionEvidenceRequired(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	app := filepath.Join(root, "resources", "app")
	if err := os.MkdirAll(app, 0700); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"", `{}`, `{"nameShort":"Antigravity","ideVersion":"2.23.0"}`, `{"nameShort":"Other","ideVersion":"1.16.5"}`, `{"nameShort":"Antigravity","ideVersion":"1.16.5","ideVersion":"1.16.5"}`} {
		if raw != "" {
			if err := os.WriteFile(filepath.Join(app, "product.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := verifiedReader(t.Context(), []string{root}); !errors.Is(err, ErrUnsupportedInstallation) {
			t.Fatal("invalid installation accepted", err)
		}
	}
	if err := os.WriteFile(filepath.Join(app, "product.json"), []byte(`{"nameShort":"Antigravity","ideVersion":"1.16.5","version":"1.107.0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := verifiedReader(t.Context(), []string{root})
	if err != nil || r.version != "1.16.5" {
		t.Fatal("valid product version ignored", err)
	}
	if _, err := r.key(); err == nil {
		t.Fatal("missing component must not fall back")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := verifiedReader(ctx, []string{root}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestUnverifiedReaderFailsClosed(t *testing.T) {
	if _, err := verifiedReader(t.Context(), nil); !errors.Is(err, ErrUnsupportedInstallation) {
		t.Fatal(err)
	}
	if _, err := DirectPages(t.Context(), "session", []byte("synthetic")); !errors.Is(err, ErrUnsupportedInstallation) {
		t.Fatal(err)
	}
}
