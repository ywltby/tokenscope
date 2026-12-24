package antigravityide

import (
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
