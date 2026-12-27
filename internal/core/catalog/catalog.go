// Package catalog resolves model names and canonical statistics identities.
// Billing, request identity and import coverage use separate evidence.
package catalog

import (
	_ "embed"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"unicode"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

//go:embed model_display_catalog.json
var embeddedCatalogJSON []byte

// SnapshotAvailability is whether the caller could load one source. A
// successfully loaded but empty snapshot is still Available.
type SnapshotAvailability uint8

const (
	NotSynced SnapshotAvailability = iota
	Available
	LoadFailed
)

// SourceLookupStatus is the independent audit outcome for one name source.
type SourceLookupStatus string

const (
	Matched               SourceLookupStatus = "matched"
	CheckedNoMatch        SourceLookupStatus = "checked_no_match"
	AmbiguousOrConflict   SourceLookupStatus = "ambiguous_or_conflict"
	UnavailableNotSynced  SourceLookupStatus = "unavailable_not_synced"
	UnavailableLoadFailed SourceLookupStatus = "unavailable_load_failed"
)

func (s SourceLookupStatus) IsUnavailable() bool {
	return s == UnavailableNotSynced || s == UnavailableLoadFailed
}

func (a SnapshotAvailability) noMatch() SourceLookupStatus {
	switch a {
	case Available:
		return CheckedNoMatch
	case LoadFailed:
		return UnavailableLoadFailed
	default:
		return UnavailableNotSynced
	}
}

type DisplayNameReason string

const (
	ResolvedCatalog    DisplayNameReason = "resolved_catalog"
	ResolvedSnapshot   DisplayNameReason = "resolved_snapshot"
	ResolvedOpenRouter DisplayNameReason = "resolved_openrouter"
	EmptyKey           DisplayNameReason = "empty_model_key"
	NoIdentityEvidence DisplayNameReason = "no_identity_evidence"
	AmbiguousIdentity  DisplayNameReason = "ambiguous_identity"
	ConflictingSources DisplayNameReason = "conflicting_sources"
	ConflictingNames   DisplayNameReason = "conflicting_names"
	NoTrustedName      DisplayNameReason = "no_trusted_name"
	SourceUnavailable  DisplayNameReason = "source_unavailable"
)

// Resolution retains the provenance and both status results even if no name
// is safe to use. CanonicalID is evidence for display only.
type Resolution struct {
	Name, CanonicalID, Source string
	Reason                    DisplayNameReason
	ModelsDevStatus           SourceLookupStatus
	OpenRouterStatus          SourceLookupStatus
}

// Entry is the name metadata from any priced or name-only snapshot row.
// CanonicalID is accepted only as an explicit models.dev relationship.
type Entry struct {
	ID, Name, CanonicalID string
}

type Snapshot struct {
	Availability SnapshotAvailability
	Entries      []Entry
}

type canonicalName struct{ raw, name string }
type keySet map[string]struct{}

type embeddedIndex struct {
	canonical                map[string]canonicalName
	aliases                  map[string]string
	canonicalLeaf, aliasLeaf map[string]keySet
}

var sharedEmbedded = sync.OnceValue(func() *embeddedIndex {
	var input struct {
		Models []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"models"`
		Aliases []struct {
			ID          string `json:"id"`
			CanonicalID string `json:"canonical_id"`
		} `json:"aliases"`
	}
	if err := json.Unmarshal(embeddedCatalogJSON, &input); err != nil {
		panic("invalid embedded model display catalog: " + err.Error())
	}
	index := &embeddedIndex{
		canonical:     make(map[string]canonicalName, len(input.Models)),
		aliases:       make(map[string]string, len(input.Aliases)),
		canonicalLeaf: make(map[string]keySet),
		aliasLeaf:     make(map[string]keySet),
	}
	addLeaf := func(m map[string]keySet, leaf, key string) {
		if m[leaf] == nil {
			m[leaf] = make(keySet)
		}
		m[leaf][key] = struct{}{}
	}
	for _, entry := range input.Models {
		id := modelid.Parse(entry.ID)
		if id.IsEmptyKey() {
			continue
		}
		key := id.IdentityKey()
		index.canonical[key] = canonicalName{entry.ID, entry.Name}
		addLeaf(index.canonicalLeaf, id.LeafKey(), key)
	}
	for _, entry := range input.Aliases {
		id, target := modelid.Parse(entry.ID), identityKey(entry.CanonicalID)
		if id.IsEmptyKey() || target == "" {
			continue
		}
		key := id.IdentityKey()
		if index.redirectsOfficialID(key, target) || key == target {
			continue
		}
		index.aliases[key] = target
		addLeaf(index.aliasLeaf, id.LeafKey(), target)
	}
	return index
})

type snapshotName struct{ display, name string }
type sourceIndex struct {
	availability SnapshotAvailability
	ids          keySet
	names        map[string][]snapshotName
}

// NameCatalog is immutable after construction. The embedded index is shared
// while live source maps belong to a single frozen pair of snapshots.
type NameCatalog struct {
	embedded              *embeddedIndex
	modelsDev, openRouter sourceIndex
	claims                map[string]string
	routerLeaves          map[string]routerIdentity
	freeTierConflicts     keySet
}

func Offline() *NameCatalog { return &NameCatalog{embedded: sharedEmbedded()} }

// FromSnapshots consumes only naming metadata, without retaining the caller's
// slices or allowing price availability to influence authority.
func FromSnapshots(modelsDev, openRouter Snapshot) *NameCatalog {
	c := Offline()
	c.modelsDev = indexSource(modelsDev)
	c.openRouter = indexSource(openRouter)
	var candidates map[string]string
	for _, row := range modelsDev.Entries {
		key, target := identityKey(row.ID), identityKey(row.CanonicalID)
		if key == "" || target == "" || c.embedded.redirectsOfficialID(key, target) {
			continue
		}
		if candidates == nil {
			candidates = make(map[string]string)
		}
		if prev, ok := candidates[key]; ok && prev != target {
			candidates[key] = ""
		} else {
			candidates[key] = target
		}
	}
	for key, target := range candidates {
		if c.claims == nil {
			c.claims = make(map[string]string)
		}
		// A discarded conflict must also block inference from an inner route.
		c.claims[strings.Clone(key)] = strings.Clone(target)
		// Resolve conflicts once per snapshot, never scan providers per event.
		leaf := key[strings.LastIndexByte(key, '/')+1:]
		if strings.HasSuffix(leaf, "free") {
			if base, _ := uniqueKey(c.embedded.aliasLeaf[leaf]); base != "" && target != base {
				if c.freeTierConflicts == nil {
					c.freeTierConflicts = make(keySet)
				}
				c.freeTierConflicts[strings.Clone(leaf)] = struct{}{}
			}
		}
	}
	c.indexRouterLeaves()
	return c
}

func indexSource(snapshot Snapshot) sourceIndex {
	s := sourceIndex{availability: snapshot.Availability}
	for _, row := range snapshot.Entries {
		key := identityKey(row.ID)
		if key == "" {
			continue
		}
		// Normalization can return a substring of the caller's text. Own the
		// compact key so retained accounting cannot omit a larger backing string.
		key = strings.Clone(key)
		if s.ids == nil {
			s.ids = make(keySet)
		}
		s.ids[key] = struct{}{}
		if name := strings.TrimSpace(row.Name); name != "" {
			if s.names == nil {
				s.names = make(map[string][]snapshotName)
			}
			s.names[key] = append(s.names[key], snapshotName{strings.Clone(row.ID), strings.Clone(name)})
		}
	}
	return s
}

func identityKey(raw string) string {
	id := modelid.Parse(raw)
	if id.IsEmptyKey() {
		return ""
	}
	return id.IdentityKey()
}

func (c *NameCatalog) canonicalIndex() *embeddedIndex {
	if c.embedded != nil {
		return c.embedded
	}
	return sharedEmbedded()
}

// OwnCatalogName does not follow aliases or statistics relationships.
func (c *NameCatalog) OwnCatalogName(raw string) (string, bool) {
	name, ok := c.canonicalIndex().canonical[identityKey(raw)]
	return name.name, ok
}

// NameForAgent mirrors the report's source-aware guard without changing
// Resolve, which can still inspect a legitimate model ID named "unknown".
func (c *NameCatalog) NameForAgent(agent model.AgentKind, raw, confirmedBase string) (string, bool) {
	if agent.IsUnknownModel(raw) {
		return "", false
	}
	got := c.Resolve(raw, confirmedBase)
	return got.Name, got.Source != "none"
}

// Resolve uses only an exact structural match or confirmed identity.
// confirmedBase is empty unless the statistics layer already verified a
// base relationship. Callers must not fall back to the input model here.
func (c *NameCatalog) Resolve(raw, confirmedBase string) Resolution {
	id := modelid.Parse(raw)
	if id.IsEmptyKey() {
		return unresolved(EmptyKey, c.modelsDev.availability.noMatch(), c.openRouter.availability.noMatch())
	}
	base := identityKey(confirmedBase)
	if _, hasNamespace := id.Namespace(); hasNamespace {
		return c.resolveNamespaced(id.IdentityKey(), base)
	}
	return c.resolveBare(id.LeafKey(), base)
}

func (c *NameCatalog) resolveNamespaced(key, base string) Resolution {
	index := c.canonicalIndex()
	mdTarget := ""
	if _, own := index.canonical[key]; own {
		mdTarget = key
	} else if base != "" {
		mdTarget = base
	} else if explicit := index.aliases[key]; explicit != "" {
		mdTarget = explicit
	} else if explicit := c.claims[key]; explicit != "" {
		mdTarget = explicit
	} else if route, ok := c.CanonicalModelKey(key); ok {
		mdTarget = route
	} else if _, exists := c.modelsDev.ids[key]; exists {
		mdTarget = key
	}
	mdCandidate := c.chooseModelsDev(prefer(mdTarget, key))
	inner, prefixed := strings.CutPrefix(key, "openrouter/")
	prefixed = prefixed && strings.Contains(inner, "/")
	var direct string
	if c.openRouter.availability == Available {
		if _, exists := c.openRouter.ids[key]; exists {
			direct = key
		} else if _, exists := c.openRouter.ids[inner]; prefixed && exists {
			direct = inner
		}
	}
	orTarget := mdTarget
	if orTarget == "" {
		orCandidate := key
		switch {
		case direct != "":
			orCandidate = direct
		case prefixed:
			orCandidate = inner
		}
		orTarget = prefer(c.openRouterCanonical(orCandidate), orCandidate)
	}
	return c.combine(orTarget, mdCandidate, c.chooseOpenRouter(direct, orTarget))
}

func (c *NameCatalog) resolveBare(leaf, base string) Resolution {
	mdTarget, mdAmbiguous := base, false
	if mdTarget == "" {
		mdTarget, mdAmbiguous = c.modelsDevBare(leaf)
	}
	router := c.routerLeaves[leaf]
	orTarget, orExplicit, orAmbiguous := router.target, router.explicit, router.ambiguous
	if mdAmbiguous {
		status := c.openRouter.availability.noMatch()
		if orAmbiguous {
			status = AmbiguousOrConflict
		} else if orTarget != "" {
			status = c.chooseOpenRouter("", orTarget).status(c.openRouter.availability)
		}
		return unresolved(AmbiguousIdentity, AmbiguousOrConflict, status)
	}
	if orAmbiguous {
		mdStatus := c.modelsDev.availability.noMatch()
		if mdTarget != "" {
			mdStatus = c.chooseModelsDev(mdTarget).status(c.modelsDev.availability)
		}
		return unresolved(AmbiguousIdentity, mdStatus, AmbiguousOrConflict)
	}
	if mdTarget != "" && orTarget != "" && mdTarget != orTarget {
		// An OpenRouter channel's implicit self ID cannot contradict a
		// verified embedded publisher identity. Explicit differing targets
		// and two weak self IDs are still genuine cross-source conflicts.
		if _, verified := c.canonicalIndex().canonical[mdTarget]; orExplicit || !verified {
			return unresolved(ConflictingSources, AmbiguousOrConflict, AmbiguousOrConflict)
		}
	}
	target := prefer(mdTarget, orTarget)
	if target == "" {
		md, or := c.modelsDev.availability.noMatch(), c.openRouter.availability.noMatch()
		if md.IsUnavailable() || or.IsUnavailable() {
			return unresolved(SourceUnavailable, md, or)
		}
		return unresolved(NoIdentityEvidence, md, or)
	}
	return c.combine(target, c.chooseModelsDev(target), c.chooseOpenRouter("", target))
}

func (c *NameCatalog) modelsDevBare(leaf string) (string, bool) {
	index := c.canonicalIndex()
	for _, set := range []keySet{index.canonicalLeaf[leaf], index.aliasLeaf[leaf]} {
		if len(set) != 0 {
			return uniqueKey(set)
		}
	}
	raw, claimed := make(keySet), make(keySet)
	for key := range c.modelsDev.ids {
		if modelid.Parse(key).LeafKey() != leaf {
			continue
		}
		raw[key] = struct{}{}
		if target := c.claims[key]; target != "" {
			claimed[target] = struct{}{}
		}
	}
	if len(claimed) != 0 {
		return uniqueKey(claimed)
	}
	return uniqueKey(raw)
}

type routerIdentity struct {
	target              string
	explicit, ambiguous bool
}

// Freeze the same conflicts for name resolution and per-request grouping.
// A grouping lookup must never scan the complete OpenRouter snapshot.
func (c *NameCatalog) indexRouterLeaves() {
	if c.openRouter.availability != Available {
		return
	}
	c.routerLeaves = make(map[string]routerIdentity)
	for key := range c.openRouter.ids {
		if strings.HasPrefix(key, "~") {
			continue
		}
		leaf := key[strings.LastIndexByte(key, '/')+1:]
		r := c.routerLeaves[leaf]
		target := key
		if canon := c.openRouterCanonical(key); canon != "" {
			target, r.explicit = canon, true
		}
		if r.target != "" && r.target != target {
			r.ambiguous = true
		}
		r.target = target
		c.routerLeaves[leaf] = r
	}
}

func uniqueKey(keys keySet) (string, bool) {
	if len(keys) != 1 {
		return "", len(keys) > 1
	}
	for key := range keys {
		return key, false
	}
	return "", false
}

func (c *NameCatalog) openRouterCanonical(key string) string {
	if _, own := c.canonicalIndex().canonical[key]; own {
		return key
	}
	prefixed := "openrouter/" + key
	aliases := c.canonicalIndex().aliases
	for _, source := range []map[string]string{aliases, c.claims} {
		if canon := prefer(source[key], source[prefixed]); canon != "" {
			return canon
		}
	}
	return ""
}

const (
	idCopyQuality = iota + 1
	formalQuality
	embeddedQuality
)

type candidate struct {
	name, canonical string
	quality         uint8
	conflict        bool
}

func (c candidate) status(availability SnapshotAvailability) SourceLookupStatus {
	if c.quality != 0 {
		return Matched
	}
	if c.conflict {
		return AmbiguousOrConflict
	}
	return availability.noMatch()
}

func (c *NameCatalog) chooseModelsDev(target string) candidate {
	if own, ok := c.canonicalIndex().canonical[target]; ok {
		return candidate{name: own.name, canonical: own.raw, quality: embeddedQuality}
	}
	official := c.modelsDev.names[target]
	var channels []snapshotName
	for key, names := range c.modelsDev.names {
		if key != target && c.claims[key] == target {
			channels = append(channels, names...)
		}
	}
	return chooseName(target, official, channels)
}

func (c *NameCatalog) chooseOpenRouter(direct, target string) candidate {
	if c.openRouter.availability != Available {
		return candidate{}
	}
	var directNames, aliases []snapshotName
	if direct != "" && direct != target {
		directNames = c.openRouter.names[direct]
	}
	for key, names := range c.openRouter.names {
		if key != target && key != direct && !strings.HasPrefix(key, "~") && c.openRouterCanonical(key) == target {
			aliases = append(aliases, names...)
		}
	}
	return chooseName(target, directNames, c.openRouter.names[target], aliases)
}

func chooseName(target string, pools ...[]snapshotName) candidate {
	for level := uint8(formalQuality); level >= idCopyQuality; level-- {
		for _, pool := range pools {
			var name string
			for _, row := range pool {
				if displayQuality(row) != level {
					continue
				}
				if name != "" && name != row.name {
					return candidate{conflict: true}
				}
				name = row.name
			}
			if name != "" {
				return candidate{name: name, canonical: target, quality: level}
			}
		}
	}
	return candidate{}
}

func displayQuality(row snapshotName) uint8 {
	leaf := row.display[strings.LastIndexByte(row.display, '/')+1:]
	if row.name != leaf && row.name != row.display || !strings.ContainsAny(row.name, "-_.") {
		return formalQuality
	}
	for _, r := range row.name {
		if unicode.IsUpper(r) || unicode.Is(unicode.Other_Uppercase, r) {
			return formalQuality
		}
	}
	return idCopyQuality
}

func (c *NameCatalog) combine(target string, md, or candidate) Resolution {
	mdStatus := md.status(c.modelsDev.availability)
	orStatus := or.status(c.openRouter.availability)
	switch {
	case md.quality == embeddedQuality:
		return Resolution{md.name, md.canonical, "models.json", ResolvedCatalog, mdStatus, orStatus}
	case md.conflict:
		return unresolved(ConflictingNames, mdStatus, orStatus)
	case md.quality == formalQuality:
		return Resolution{md.name, md.canonical, "models.dev-snapshot", ResolvedSnapshot, mdStatus, orStatus}
	case or.quality == formalQuality:
		return Resolution{or.name, or.canonical, "openrouter-snapshot", ResolvedOpenRouter, mdStatus, orStatus}
	case md.quality == idCopyQuality:
		return Resolution{md.name, md.canonical, "models.dev-snapshot", ResolvedSnapshot, mdStatus, orStatus}
	case or.conflict:
		return unresolved(ConflictingNames, mdStatus, orStatus)
	case or.quality == idCopyQuality:
		return Resolution{or.name, or.canonical, "openrouter-snapshot", ResolvedOpenRouter, mdStatus, orStatus}
	case mdStatus.IsUnavailable() || orStatus.IsUnavailable():
		return unresolved(SourceUnavailable, mdStatus, orStatus)
	default:
		result := unresolved(NoTrustedName, mdStatus, orStatus)
		result.CanonicalID = target
		return result
	}
}

func unresolved(reason DisplayNameReason, md, or SourceLookupStatus) Resolution {
	return Resolution{Source: "none", Reason: reason, ModelsDevStatus: md, OpenRouterStatus: or}
}

func prefer(first, fallback string) string {
	if first != "" {
		return first
	}
	return fallback
}

// RetainedBytes conservatively charges the per-snapshot maps, key/name text,
// and slice capacities. The shared embed is static data and not charged here.
func (c *NameCatalog) RetainedBytes() uint64 {
	var total uint64
	add := func(n uint64) {
		if math.MaxUint64-total < n {
			total = math.MaxUint64
			return
		}
		total += n
	}
	// Cover string/slice headers, buckets and their reserved space, plus a
	// small-map allowance. Count retained names separately from headers.
	count := func(n int, per uint64) {
		if uint64(n) > math.MaxUint64/per {
			add(math.MaxUint64)
		} else {
			add(uint64(n) * per)
		}
	}
	if c.claims != nil {
		add(256)
		count(len(c.claims), 128)
	}
	if c.routerLeaves != nil {
		// Keys and targets share text with the already charged indexes.
		add(256)
		count(len(c.routerLeaves), 128)
	}
	if c.freeTierConflicts != nil {
		add(256)
		count(len(c.freeTierConflicts), 64)
		for leaf := range c.freeTierConflicts {
			add(uint64(len(leaf)))
		}
	}
	for from, to := range c.claims {
		add(uint64(len(from)))
		add(uint64(len(to)))
	}
	for _, src := range []*sourceIndex{&c.modelsDev, &c.openRouter} {
		if src.ids != nil {
			add(256)
			count(len(src.ids), 64)
		}
		for id := range src.ids {
			add(uint64(len(id)))
		}
		if src.names != nil {
			add(256)
			count(len(src.names), 128)
		}
		for key, pool := range src.names {
			add(uint64(len(key)))
			count(cap(pool), 32)
			for _, row := range pool {
				add(uint64(len(row.display)))
				add(uint64(len(row.name)))
			}
		}
	}
	return total
}
