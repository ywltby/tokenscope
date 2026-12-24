package antigravityide

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"path/filepath"
	"sync"
)

const maxLanguageServerBytes = 512 << 20

type conversationKeyContextKey struct{}

// Reader state belongs to one collection. No data from a previous installation
// or a previous grant survives in a process-wide cache.
type sessionReader struct {
	version string
	key     func() ([]byte, error)
}

func readerFrom(ctx context.Context) (*sessionReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, _ := ctx.Value(conversationKeyContextKey{}).(*sessionReader)
	if r == nil || r.version != Version {
		return nil, ErrUnsupportedInstallation
	}
	return r, nil
}

// WithConversationKey is used only by synthetic tests and isolated acceptance.
func WithConversationKey(ctx context.Context, key []byte) context.Context {
	copyKey := append([]byte(nil), key...)
	return context.WithValue(ctx, conversationKeyContextKey{}, &sessionReader{version: Version, key: func() ([]byte, error) {
		if len(copyKey) != 32 {
			return nil, errIncomplete
		}
		return copyKey, nil
	}})
}

func verifiedReader(ctx context.Context, roots []string) (*sessionReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range roots {
		var product struct {
			Name    string `json:"nameShort"`
			Version string `json:"ideVersion"`
		}
		err := WithStableFile(ctx, filepath.Join(root, "resources", "app", "product.json"), 4<<20, func(data []byte) error {
			return json.Unmarshal(data, &product)
		})
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || product.Name != "Antigravity" || product.Version != Version {
			continue
		}
		return &sessionReader{version: product.Version, key: sync.OnceValues(func() ([]byte, error) {
			key := installedConversationKey(ctx, []string{root})
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if len(key) != 32 {
				return nil, ErrUnsupportedInstallation
			}
			return key, nil
		})}, nil
	}
	return nil, ErrUnsupportedInstallation
}

var ErrUnsupportedInstallation = errors.New("compatible legacy Antigravity IDE installation required")

type ReaderScope uint8

const (
	InjectedOnly ReaderScope = iota
	AcceptanceFixture
	LocalInstallation
)

// PrepareReader is called only for an enabled source. Isolated callers never
// discover a host installation, including when fixture input is missing.
func PrepareReader(ctx context.Context, scope ReaderScope) (context.Context, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := readerFrom(ctx); err == nil {
		return ctx, nil
	}
	if scope == AcceptanceFixture {
		return isolatedReader(ctx)
	}
	if scope != LocalInstallation {
		return nil, ErrUnsupportedInstallation
	}
	reader, err := verifiedReader(ctx, installedIDEApplicationRoots())
	if err != nil {
		return nil, err
	}
	return context.WithValue(ctx, conversationKeyContextKey{}, reader), nil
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
