// Package modelid represents model IDs without applying price, display-name,
// or statistics-grouping claims to their structural identity.
package modelid

import (
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

// Identity preserves the raw channel and variant spelling as well as the
// pricing leaf's structural boundaries.
type Identity struct {
	raw, namespace, leaf, base, variant string
	baseKey, variantKey                 string
	hasNamespace, hasVariant            bool
}

// Parse splits at the last slash and then the first colon in the leaf.
// A present but empty namespace or variant is different from an absent one.
func Parse(raw string) Identity {
	var id Identity
	id.raw = strings.TrimSpace(raw)
	id.leaf = id.raw
	if i := strings.LastIndexByte(id.raw, '/'); i >= 0 {
		id.hasNamespace = true
		id.namespace, id.leaf = id.raw[:i], id.raw[i+1:]
	}
	id.base, id.variant, id.hasVariant = strings.Cut(id.leaf, ":")
	id.baseKey = EquivalenceFragment(id.base)
	if id.hasVariant {
		id.variantKey = EquivalenceFragment(id.variant)
	}
	return id
}

func (id Identity) Raw() string                { return id.raw }
func (id Identity) Namespace() (string, bool)  { return id.namespace, id.hasNamespace }
func (id Identity) Leaf() string               { return id.leaf }
func (id Identity) Base() string               { return id.base }
func (id Identity) Variant() (string, bool)    { return id.variant, id.hasVariant }
func (id Identity) BaseKey() string            { return id.baseKey }
func (id Identity) VariantKey() (string, bool) { return id.variantKey, id.hasVariant }
func (id Identity) IsEmptyKey() bool           { return id.baseKey == "" }

func (id Identity) LeafKey() string {
	if id.hasVariant {
		return id.baseKey + ":" + id.variantKey
	}
	return id.baseKey
}

func (id Identity) IdentityKey() string { return EquivalenceFragment(id.raw) }

// IdentityKey normalizes the trimmed full ID while retaining every slash
// and colon. It does not confirm aliases or strip channel or variant context.
func IdentityKey(raw string) string { return EquivalenceFragment(strings.TrimSpace(raw)) }

// IdentityKey strips every ASCII hyphen. Keep these tagged keys outside
// its range so even a real model spelling the tag has a distinct identity.
const MissingKey = "mimo:missing-model"
const rawPrefix = "mimo:raw-model:"

func MiMoIdentity(raw string, missing bool) string {
	if missing {
		return MissingKey
	}
	if key := IdentityKey(raw); key != "" {
		return key
	}
	return MiMoLiteralKey(raw)
}

func MiMoLiteralKey(raw string) string {
	return rawPrefix + hex.EncodeToString([]byte(raw))
}

const routePrefix = "qoder:route-label:"

// RouteLabel is the selector name, never a claim about the backend version.
// Keep the raw key in history, filters and details. See stats-semantics §2.10.
func RouteLabel(raw string) string {
	switch raw {
	case "dfmodel":
		return "DeepSeek-Flash"
	case "qfmodel":
		return "Qwen3.8-Flash"
	case "gfmodel":
		return "GLM-5.3-Flash"
	}
	return raw
}

func IsRouteKey(key string) bool { return strings.HasPrefix(key, routePrefix) }

func RouteKey(label string) string {
	return routePrefix + hex.EncodeToString([]byte(label))
}

func IsTaggedKey(key string) bool {
	return key == MissingKey || strings.HasPrefix(key, rawPrefix) || IsRouteKey(key)
}

// EquivalenceFragment folds ASCII uppercase and removes ASCII "-", ".", and
// "_". Other characters, including whitespace and Unicode case, stay intact.
func EquivalenceFragment(text string) string {
	for i := range len(text) {
		c := text[i]
		if c == '-' || c == '.' || c == '_' || (c >= 'A' && c <= 'Z') {
			var out strings.Builder
			out.Grow(len(text))
			out.WriteString(text[:i])
			for ; i < len(text); i++ {
				switch c := text[i]; c {
				case '-', '.', '_':
					continue
				default:
					if c >= 'A' && c <= 'Z' {
						c += 'a' - 'A'
					}
					out.WriteByte(c)
				}
			}
			return out.String()
		}
	}
	return text
}

// Boundaries returns increasing rune offsets of explicit separators in the
// compressed base key. The start and end are excluded.
func (id Identity) Boundaries() []int {
	var out []int
	total := utf8.RuneCountInString(id.baseKey)
	offset := 0
	for _, r := range id.base {
		switch r {
		case '-', '.', '_':
			if offset > 0 && offset < total && (len(out) == 0 || out[len(out)-1] != offset) {
				out = append(out, offset)
			}
		default:
			offset++
		}
	}
	return out
}

// BasePrefix returns the first n runes of the compressed base key.
func (id Identity) BasePrefix(n int) string {
	if n <= 0 {
		return ""
	}
	for i := range id.baseKey {
		if n == 0 {
			return id.baseKey[:i]
		}
		n--
	}
	return id.baseKey
}
