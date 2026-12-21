package catalog

import (
	"strings"

	"github.com/ywltby/tokenscope/internal/core/modelid"
)

// QualifiedRoute accepts only a complete, embedded publisher/model ID behind
// one or more channels. A bare name, a price, or a shared leaf cannot prove it.
// The caller supplies a normalized statistics key after explicit mappings.
func (c *NameCatalog) QualifiedRoute(key string) (string, bool) {
	last := strings.LastIndexByte(key, '/')
	if last <= 0 {
		return "", false
	}
	separator := strings.LastIndexByte(key[:last], '/')
	if separator <= 0 || !validRoute(key) || strings.Contains(key, ":") {
		return "", false
	}
	base := key[separator+1:]
	index := c.canonicalIndex()
	official, ok := index.canonical[base]
	if !ok {
		return "", false
	}
	for path := key; path != base; {
		if target, exists := c.claims[path]; exists && target != base {
			return "", false
		}
		if target := index.aliases[path]; target != "" && target != base {
			return "", false
		}
		// A channel may publish a distinct model at an otherwise identical
		// route. Preserve its own name unless a relationship confirms it.
		if c.claims[path] != base && index.aliases[path] != base {
			for _, names := range [][]snapshotName{c.modelsDev.names[path], c.openRouter.names[path]} {
				for _, name := range names {
					if displayQuality(name) == formalQuality && name.name != official.name {
						return "", false
					}
				}
			}
		}
		_, path, _ = strings.Cut(path, "/")
	}
	return base, true
}

func validRoute(key string) bool {
	return !strings.HasPrefix(key, "/") && !strings.Contains(key, "//") &&
		!strings.HasPrefix(key, "~") && !strings.Contains(key, "/~")
}

// A snapshot may repeat either the complete route or its leaf as the name.
// Do not let that copy hide a real name from the publisher.
func (r Resolution) HasLabelFor(raw string) bool {
	if r.Name == "" {
		return false
	}
	if r.Reason == ResolvedCatalog || !strings.Contains(raw, "/") {
		return true
	}
	if strings.Contains(r.Name, "/") && modelid.Parse(r.Name).LeafKey() == modelid.Parse(raw).LeafKey() {
		return false
	}
	return displayQuality(snapshotName{raw, r.Name}) != idCopyQuality
}

// RouteLabel is for presentation only, after the full ID failed. Keep the
// original leaf spelling for unrecognized models, including any variant.
func (c *NameCatalog) RouteLabel(raw string) string {
	id := modelid.Parse(raw)
	leaf := id.Leaf()
	if leaf == "" || leaf == id.Raw() {
		return raw
	}
	key := id.IdentityKey()
	if !validRoute(key) || id.IsEmptyKey() {
		return leaf
	}
	for {
		if _, declared := c.claims[key]; declared {
			return leaf
		}
		_, inner, ok := strings.Cut(key, "/")
		if !ok {
			return leaf
		}
		// Only the final bare lookup needs to examine all same-leaf names.
		// Skip unknown intermediate channels without scanning both sources.
		key = inner
		if strings.Contains(inner, "/") {
			index := c.canonicalIndex()
			_, official := index.canonical[inner]
			_, md := c.modelsDev.ids[inner]
			_, or := c.openRouter.ids[inner]
			if !official && !md && !or && index.aliases[inner] == "" && !strings.HasPrefix(inner, "openrouter/") {
				continue
			}
		}
		got := c.Resolve(inner, "")
		switch got.Reason {
		case AmbiguousIdentity, ConflictingSources, ConflictingNames:
			return leaf
		}
		if got.HasLabelFor(raw) && modelid.Parse(got.CanonicalID).LeafKey() == id.LeafKey() {
			return got.Name
		}
	}
}
