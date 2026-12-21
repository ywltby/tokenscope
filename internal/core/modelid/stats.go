package modelid

import (
	"errors"
	"math"
	"slices"
	"strings"
	"unsafe"
)

// StatsRelation contains the identifier and optional explicit canonical
// identifier of an entry from a validated models.dev snapshot. Embedded and
// name-only catalog entries, price matching, and CCS coverage do not supply
// these claims.
type StatsRelation struct {
	ID               string
	CanonicalModelID string
}

// StatsGrouping is an immutable statistics-only mapping. The zero value
// uses the confirmed offline aliases without any catalog evidence.
type StatsGrouping struct {
	aliases []statsAlias
}

type statsAlias struct {
	alias string
	base  string
}

// NewStatsGrouping freezes eligible direct catalog relationships. The caller
// supplies sanitized entries, before any later price candidate admission.
func NewStatsGrouping(relations []StatsRelation) StatsGrouping {
	// Presence with an empty value records an ambiguous claim. A valid
	// base is necessarily nonempty. Further evidence cannot undo a conflict.
	claims := make(map[string]string)
	record := func(raw, base string) {
		key := IdentityKey(raw)
		if _, fixed := confirmedStatsBase(key); fixed {
			return
		}
		if prior, exists := claims[key]; exists && prior != base {
			claims[key] = ""
		} else {
			claims[key] = base
		}
	}
	for _, relation := range relations {
		provider, route, ok := strings.Cut(relation.ID, "/")
		if !ok || provider == "" || relation.CanonicalModelID == "" {
			continue
		}
		base, ok := statsCatalogBase(relation.ID, relation.CanonicalModelID)
		if !ok {
			continue
		}
		record(relation.ID, base)
		// Only the exact openrouter provider exposes its qualified inner
		// route as another alias. This does not project to a bare leaf.
		if provider == "openrouter" && strings.ContainsRune(route, '/') {
			record(route, base)
		}
	}
	usable := func(alias, base string) bool {
		if base == "" || alias == base {
			return false
		}
		target, exists := claims[base]
		// The target must already be a direct lookup key. Don't follow a
		// chain, a cycle, or an ambiguous target to infer extra evidence.
		return !exists || target == base
	}
	n := 0
	for alias, base := range claims {
		if usable(alias, base) {
			n++
		}
	}
	if n == 0 {
		return StatsGrouping{}
	}
	aliases := make([]statsAlias, 0, n)
	for alias, base := range claims {
		if usable(alias, base) {
			// Freeze just these strings, not a larger input string that
			// may back a normalized substring.
			aliases = append(aliases, statsAlias{alias: strings.Clone(alias), base: strings.Clone(base)})
		}
	}
	slices.SortFunc(aliases, func(a, b statsAlias) int { return strings.Compare(a.alias, b.alias) })
	return StatsGrouping{aliases: aliases}
}

// KeyFor returns the grouping key for statistics and model drill-down. It
// does not rewrite model identifiers for pricing or CCS coverage.
func (g StatsGrouping) KeyFor(raw string) string {
	key := IdentityKey(raw)
	if base, ok := g.confirmedBase(key); ok {
		return base
	}
	return key
}

// ConfirmedBaseFor supplies a display-name resolver with only affirmative
// identity evidence. An unconfirmed model's structural key is not evidence.
func (g StatsGrouping) ConfirmedBaseFor(raw string) (string, bool) {
	return g.confirmedBase(IdentityKey(raw))
}

func (g StatsGrouping) confirmedBase(key string) (string, bool) {
	if base, fixed := confirmedStatsBase(key); fixed {
		return base, true
	}
	i, ok := slices.BinarySearchFunc(g.aliases, key, func(entry statsAlias, wanted string) int {
		return strings.Compare(entry.alias, wanted)
	})
	if ok {
		return g.aliases[i].base, true
	}
	return "", false
}

// AliasesTo returns the dynamic aliases for a normalized key in lexical
// order. It excludes fixed aliases and owns its returned slice.
func (g StatsGrouping) AliasesTo(normalizedKey string) []string {
	var aliases []string
	for _, pair := range g.aliases {
		if pair.base == normalizedKey {
			aliases = append(aliases, pair.alias)
		}
	}
	return aliases
}

// RetainedBytes counts alias storage attributable to this grouping, not
// static aliases or transient construction data. The frozen backing array
// and each cloned string are accounted for separately.
func (g StatsGrouping) RetainedBytes() (int, error) {
	const slot = int(unsafe.Sizeof(statsAlias{}))
	if cap(g.aliases) > math.MaxInt/slot {
		return 0, errStatsRetainedBytes
	}
	total := cap(g.aliases) * slot
	for _, pair := range g.aliases {
		if len(pair.alias) > math.MaxInt-total {
			return 0, errStatsRetainedBytes
		}
		total += len(pair.alias)
		if len(pair.base) > math.MaxInt-total {
			return 0, errStatsRetainedBytes
		}
		total += len(pair.base)
	}
	return total, nil
}

var errStatsRetainedBytes = errors.New("模型统计别名的内存计量溢出")

func confirmedStatsBase(key string) (string, bool) {
	switch key {
	case "hy3", "tencent/hy3", "tencent/hy3:free":
		return "tencent/hy3", true
	case "claudeopus47", "anthropic/claudeopus47":
		return "anthropic/claudeopus47", true
	case "deepseekv41flash", "deepseek/deepseekv41flash":
		return "deepseek/deepseekv41flash", true
	default:
		return ConfirmedCoverageBase(key)
	}
}

func statsCatalogBase(sourceRaw, baseRaw string) (string, bool) {
	source, base := Parse(sourceRaw), Parse(baseRaw)
	namespace, hasNamespace := base.Namespace()
	if !hasNamespace || namespace == "" || strings.ContainsAny(namespace, "/:") ||
		base.IsEmptyKey() || source.BaseKey() != base.BaseKey() {
		return "", false
	}
	if _, has := base.Variant(); has {
		return "", false
	}
	if variant, has := source.VariantKey(); has && variant != "free" {
		return "", false
	}
	key := base.IdentityKey()
	if fixed, ok := confirmedStatsBase(key); ok {
		return fixed, true
	}
	return key, true
}
