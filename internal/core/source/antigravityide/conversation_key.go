package antigravityide

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
)

const (
	// legacyConversationKey is only a compatibility fallback when no installed
	// IDE key can be read. New installations resolve the key from their own
	// bundled IDE files instead.
	legacyConversationKey  = "safeCodeiumworldKeYsecretBalloon"
	maxLanguageServerBytes = 512 << 20
)

type conversationKeyContextKey struct{}

// WithConversationKey supplies an explicit 32-byte AES-256 key to the direct
// reader. It is for synthetic fixtures and isolated acceptance runs; product
// callers leave it unset so the key is resolved from the installed 1.16.5 IDE.
func WithConversationKey(ctx context.Context, key []byte) context.Context {
	return context.WithValue(ctx, conversationKeyContextKey{}, append([]byte(nil), key...))
}

var (
	conversationKeyMu       sync.Mutex
	resolvedConversationKey []byte
)

func conversationKeyFor(ctx context.Context) ([]byte, error) {
	if key, ok := ctx.Value(conversationKeyContextKey{}).([]byte); ok {
		if len(key) != 32 {
			return nil, errIncomplete
		}
		return key, nil
	}

	conversationKeyMu.Lock()
	defer conversationKeyMu.Unlock()
	if len(resolvedConversationKey) == 32 {
		return resolvedConversationKey, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := installedConversationKey(ctx, installedIDEApplicationRoots())
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(key) != 32 {
		key = []byte(legacyConversationKey)
	}
	resolvedConversationKey = key
	return key, nil
}

// installedConversationKey reads the key from the first installed IDE whose
// bundled language-server file exposes the known format context. It never
// launches the IDE or the language server.
func installedConversationKey(ctx context.Context, roots []string) []byte {
	for _, root := range roots {
		var key []byte
		err := WithStableFile(ctx, conversationKeyFile(root), maxLanguageServerBytes, func(data []byte) error {
			key = languageServerConversationKey(data)
			return nil
		})
		if err == nil && len(key) == 32 {
			return key
		}
		if ctx.Err() != nil {
			return nil
		}
	}
	return nil
}

func conversationKeyFile(root string) string {
	return filepath.Join(root, "resources", "app", "extensions", "antigravity", "bin",
		"language_server_windows_x64.exe")
}

// languageServerConversationKey recovers the 32-byte key from the string
// neighborhood compiled into the 1.16.5 language-server binary. The extractor
// does not search for the key value; only neighboring format strings locate it.
func languageServerConversationKey(data []byte) []byte {
	if key := keyBefore(data, []byte("Failed to generate worktree name")); key != nil {
		return key
	}
	return keyAfter(data, []byte("failed to get patch for repo: %s"))
}

func keyBefore(data, anchor []byte) []byte {
	for remaining := data; ; {
		i := bytes.Index(remaining, anchor)
		if i < 0 {
			return nil
		}
		if i >= 32 {
			if key := printableConversationKey(remaining[i-32 : i]); key != nil {
				return key
			}
		}
		remaining = remaining[i+1:]
	}
}

func keyAfter(data, anchor []byte) []byte {
	for remaining := data; ; {
		i := bytes.Index(remaining, anchor)
		if i < 0 {
			return nil
		}
		start := i + len(anchor)
		if start+32 <= len(remaining) {
			if key := printableConversationKey(remaining[start : start+32]); key != nil {
				return key
			}
		}
		remaining = remaining[start:]
	}
}

func printableConversationKey(raw []byte) []byte {
	if len(raw) != 32 {
		return nil
	}
	for _, b := range raw {
		if b < 33 || b > 126 {
			return nil
		}
	}
	return append([]byte(nil), raw...)
}
