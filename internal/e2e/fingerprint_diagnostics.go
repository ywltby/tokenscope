package e2e

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
)

type fingerprintChange struct {
	Kind string `json:"kind"`
	ID   string `json:"entry"`
}

type fingerprintDifference struct {
	Boundary string              `json:"boundary"`
	Changes  []fingerprintChange `json:"changes"`
}

type realDataGuard struct {
	root       string
	before     string
	key        [32]byte
	entries    map[string]fingerprintEntry
	incomplete bool
}

type realDataVerifier func(context.Context, string) (string, *fingerprintDifference, error)

func newRealDataGuard(ctx context.Context, root string) (*realDataGuard, error) {
	g := &realDataGuard{root: root, entries: make(map[string]fingerprintEntry)}
	rand.Read(g.key[:])
	var err error
	g.before, err = scanFingerprint(ctx, root, g.entries)
	return g, fingerprintReadError(ctx, err)
}

func fingerprintReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		// Filesystem errors can include a protected name or path.
		return errors.New("could not read protected TokenScope tree fingerprint")
	}
	return nil
}

func (g *realDataGuard) check(ctx context.Context, boundary string) (string, *fingerprintDifference, error) {
	current := make(map[string]fingerprintEntry)
	digest, err := scanFingerprint(ctx, g.root, current)
	if err := fingerprintReadError(ctx, err); err != nil {
		g.incomplete = true
		return "", nil, err
	}
	if digest == g.before {
		return digest, nil, nil
	}
	g.incomplete = true
	diff := &fingerprintDifference{Boundary: boundary}
	add := func(name, kind string) {
		token := hmac.New(sha256.New, g.key[:])
		token.Write([]byte(name))
		diff.Changes = append(diff.Changes, fingerprintChange{Kind: kind, ID: hex.EncodeToString(token.Sum(nil)[:16])})
	}
	for name, old := range g.entries {
		next, exists := current[name]
		if !exists {
			add(name, "removed")
			continue
		}
		if old.mode != next.mode || old.size != next.size || old.mtime != next.mtime {
			add(name, "metadata")
		}
		if old.content != next.content {
			add(name, "content")
		}
	}
	for name := range current {
		if _, exists := g.entries[name]; !exists {
			add(name, "added")
		}
	}
	slices.SortFunc(diff.Changes, func(a, b fingerprintChange) int {
		if cmp := strings.Compare(a.ID, b.ID); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	return digest, diff, errors.New("real TokenScope data fingerprint changed")
}
