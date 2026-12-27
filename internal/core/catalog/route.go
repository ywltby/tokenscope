package catalog

import (
	"strings"

	"github.com/ywltby/tokenscope/internal/core/modelid"
)

// RedirectsOfficialID guards both a publisher ID and the inner ID projected
// by the openrouter provider. A matching projection remains valid evidence.
func RedirectsOfficialID(raw, target string) bool {
	return sharedEmbedded().redirectsOfficialID(modelid.IdentityKey(raw), modelid.IdentityKey(target))
}

func (i *embeddedIndex) redirectsOfficialID(key, target string) bool {
	if _, own := i.canonical[key]; own {
		return target != key
	}
	if inner, ok := strings.CutPrefix(key, "openrouter/"); ok {
		_, own := i.canonical[inner]
		return own && inner != target
	}
	return false
}

// CanonicalModelKey takes a normalized ID. A billing alias needs a direct
// catalog relationship. Never infer a version from a display string.
func (c *NameCatalog) CanonicalModelKey(key string) (string, bool) {
	if !validRoute(key) {
		return "", false
	}
	last := strings.LastIndexByte(key, '/')
	leaf := key[last+1:]
	index := c.canonicalIndex()
	if strings.HasSuffix(leaf, "free") && len(index.canonicalLeaf[leaf]) == 0 {
		return c.freeTierKey(key, leaf)
	}
	if strings.Contains(key, ":") {
		return "", false
	}
	if _, own := index.canonical[key]; own {
		return key, true
	}
	base := key
	if last > 0 {
		base = key[strings.LastIndexByte(key[:last], '/')+1:]
	}
	if _, ok := index.canonical[base]; !ok {
		var ambiguous bool
		base, ambiguous = uniqueKey(index.canonicalLeaf[leaf])
		router := c.routerLeaves[leaf]
		if ambiguous || base == "" || router.ambiguous || (router.explicit && router.target != base) {
			return "", false
		}
	}
	official := index.canonical[base]
	for path := key; path != base && path != leaf; {
		claim, exists := c.claims[path]
		if exists && claim != base {
			return "", false
		}
		alias := index.aliases[path]
		if alias != "" && alias != base {
			return "", false
		}
		// A channel may publish a distinct model at an otherwise identical
		// route. Preserve its own name unless a relationship confirms it.
		if claim != base && alias != base {
			for _, names := range [][]snapshotName{c.modelsDev.names[path], c.openRouter.names[path]} {
				for _, name := range names {
					if displayQuality(name) == formalQuality && name.name != official.name && modelid.IdentityKey(name.name) != leaf {
						return "", false
					}
				}
			}
		}
		_, path, _ = strings.Cut(path, "/")
	}
	return base, true
}

// A qualified ID must be listed in its own right. For a bare ID, all
// declarations for that leaf must agree. Compare the complete model version
// against the declared target, including any preview or date component.
func (c *NameCatalog) freeTierKey(key, leaf string) (string, bool) {
	index := c.canonicalIndex()
	base := index.aliases[key]
	if key == leaf {
		base, _ = uniqueKey(index.aliasLeaf[leaf])
		router := c.routerLeaves[leaf]
		if _, conflict := c.freeTierConflicts[leaf]; conflict || router.ambiguous || (router.explicit && router.target != base) {
			return "", false
		}
	}
	if _, official := index.canonical[base]; !official {
		return "", false
	}
	if claim, exists := c.claims[key]; exists && claim != base {
		return "", false
	}
	version := base[strings.LastIndexByte(base, '/')+1:]
	if leaf != version+"free" && leaf != version+":free" {
		return "", false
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
