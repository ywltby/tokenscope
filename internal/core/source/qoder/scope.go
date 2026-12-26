package qoder

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"path/filepath"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
)

// ReaderScope controls where Qoder master keys may be recovered.
type ReaderScope uint8

const (
	// InjectedOnly refuses OS installation discovery and uses only an injected key ring.
	InjectedOnly ReaderScope = iota
	// AcceptanceFixture recovers keys only inside <acceptanceRoot>/sources/<app>-install.
	AcceptanceFixture
	// LocalInstallation permits probing the host installation in production builds.
	LocalInstallation
)

type keyRingContextKey struct{}
type acceptanceRootContextKey struct{}

// WithKeyRing injects an explicit key ring for the duration of ctx.
func WithKeyRing(ctx context.Context, ring *KeyRing) context.Context {
	return context.WithValue(ctx, keyRingContextKey{}, ring)
}

func keyRingFromContext(ctx context.Context) (*KeyRing, bool) {
	if ctx == nil {
		return nil, false
	}
	ring, ok := ctx.Value(keyRingContextKey{}).(*KeyRing)
	return ring, ok
}

// WithAcceptanceRoot binds acceptanceRoot to ctx for standalone helpers.
func WithAcceptanceRoot(ctx context.Context, acceptanceRoot string) context.Context {
	return context.WithValue(ctx, acceptanceRootContextKey{}, acceptanceRoot)
}

func acceptanceRootFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	root, _ := ctx.Value(acceptanceRootContextKey{}).(string)
	return root
}

// NewStaticKeyRing constructs a key ring directly from caller-supplied 32-byte AES keys.
func NewStaticKeyRing(keys ...[]byte) (*KeyRing, error) {
	loaded := make([]loadedKey, 0, len(keys))
	for _, raw := range keys {
		if len(raw) != masterKeySize {
			return nil, ErrMasterKeyUnavailable
		}
		block, err := aes.NewCipher(raw)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		keyCopy := append([]byte(nil), raw...)
		loaded = append(loaded, loadedKey{key: keyCopy, aead: aead})
	}
	return &KeyRing{keys: loaded}, nil
}

func sessionKeys(ctx context.Context, app App, acceptanceRoot string) (*KeyRing, error) {
	scope := LocalInstallation
	if acceptanceRoot != "" {
		scope = AcceptanceFixture
	}
	return PrepareKeyRing(ctx, app, scope, acceptanceRoot)
}

// PrepareKeyRing resolves a key ring matching the requested isolation scope.
// An explicit ring attached via WithKeyRing takes precedence for tests and fixtures.
func PrepareKeyRing(ctx context.Context, app App, scope ReaderScope, acceptanceRoot string) (*KeyRing, error) {
	if err := app.validate(); err != nil {
		return nil, err
	}
	if injected, ok := keyRingFromContext(ctx); ok {
		if injected != nil {
			return injected, nil
		}
		return &KeyRing{acceptanceRoot: acceptanceRoot}, nil
	}
	if err := recordScope(app, scope, acceptanceRoot); err != nil {
		return nil, err
	}
	if scope == InjectedOnly || (scope == LocalInstallation && !localInstallAllowed) {
		return &KeyRing{acceptanceRoot: acceptanceRoot}, nil
	}
	if scope == AcceptanceFixture || strings.TrimSpace(acceptanceRoot) != "" {
		return prepareAcceptanceKeyRing(app, acceptanceRoot)
	}
	return NewKeyRing(app)
}

func prepareAcceptanceKeyRing(app App, acceptanceRoot string) (*KeyRing, error) {
	if strings.TrimSpace(acceptanceRoot) == "" {
		return &KeyRing{}, nil
	}
	installDir := filepath.Join(acceptanceRoot, "sources", string(app)+"-install")
	scoped, err := discovery.ScopedPath(installDir, acceptanceRoot)
	if err != nil {
		return &KeyRing{acceptanceRoot: acceptanceRoot}, nil
	}
	info, err := fsutil.InspectNoFollow(scoped)
	if err != nil || info.Reparse || !info.IsDir {
		return &KeyRing{acceptanceRoot: acceptanceRoot}, nil
	}
	return &KeyRing{
		sources:        runtimeSourcesScoped([]string{scoped}, acceptanceRoot),
		acceptanceRoot: acceptanceRoot,
	}, nil
}
