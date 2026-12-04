package catalog

import (
	"slices"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/modelid"
)

// The Rust test injects a synthetic embedded index, not host catalog data.
// Keep the Go fixture private and avoid adding a runtime override API.
func portSyntheticDisplayIndex(models, aliases []Entry) *embeddedIndex {
	i := &embeddedIndex{canonical: map[string]canonicalName{}, aliases: map[string]string{}, canonicalLeaf: map[string]keySet{}, aliasLeaf: map[string]keySet{}}
	add := func(index map[string]keySet, key, member string) {
		if index[key] == nil {
			index[key] = keySet{}
		}
		index[key][member] = struct{}{}
	}
	for _, e := range models {
		id := modelid.Parse(e.ID)
		i.canonical[id.IdentityKey()] = canonicalName{raw: e.ID, name: e.Name}
		add(i.canonicalLeaf, id.LeafKey(), id.IdentityKey())
	}
	for _, e := range aliases {
		id := modelid.Parse(e.ID)
		target := modelid.Parse(e.CanonicalID).IdentityKey()
		i.aliases[id.IdentityKey()] = target
		add(i.aliasLeaf, id.LeafKey(), target)
	}
	return i
}

// model_display_name_catalog.rs:577. Missing, self, or unlisted current
// canonical targets never revive a stale history alias, while the positive
// control proves that Rust's intentionally leaked history would be visible.
func TestPortDisplayCatalogRetiredAliasDoesNotOverrideCurrentEntry(t *testing.T) {
	models := []Entry{{ID: "publisher/current", Name: "Current Model"}, {ID: "publisher/old", Name: "Old Model"}}
	aliases := []Entry{{ID: "relay/retargeted-m", CanonicalID: "publisher/current"}, {ID: "retired/gone-m", CanonicalID: "publisher/old"}}
	raws := []string{"relay/present-m", "Relay/Present_M", "relay/present.m", "present-m"}
	for _, reverse := range []bool{false, true} {
		if reverse {
			slices.Reverse(models)
			slices.Reverse(aliases)
		}
		embedded := portSyntheticDisplayIndex(models, aliases)
		p := &NameCatalog{embedded: embedded}
		for _, raw := range raws {
			if got := p.Resolve(raw, ""); got.Name != "" || got.Reason != SourceUnavailable {
				t.Errorf("raw alias unexpectedly resolved offline %s: %+v", raw, got)
			}
		}
		for _, tc := range []struct{ raw, name string }{{"retired/gone-m", "Old Model"}, {"relay/retargeted-m", "Current Model"}} {
			if got := p.Resolve(tc.raw, ""); got.Name != tc.name {
				t.Errorf("legitimate retained mapping %s: %+v", tc.raw, got)
			}
		}
		for _, target := range []string{"", "relay/present-m", "publisher/new"} {
			p = FromSnapshots(Snapshot{Availability: Available, Entries: []Entry{{ID: "relay/present-m", CanonicalID: target}}}, Snapshot{})
			p.embedded = embedded
			for _, raw := range raws {
				if got := p.Resolve(raw, ""); got.Name != "" {
					t.Errorf("unusable claim %q revived stale display %s: %+v", target, raw, got)
				}
			}
		}
		own := []Entry{{ID: "publisher/old", Name: "Old Model"}, {ID: "relay/present-m", Name: "Relay Present Model"}}
		if reverse {
			slices.Reverse(own)
		}
		p = &NameCatalog{embedded: portSyntheticDisplayIndex(own, []Entry{{ID: "retired/gone-m", CanonicalID: "publisher/old"}})}
		for _, raw := range raws {
			if got := p.Resolve(raw, ""); got.Name != "Relay Present Model" {
				t.Errorf("valid own canonical name lost for %s: %+v", raw, got)
			}
		}
	}
	leaked := &NameCatalog{embedded: portSyntheticDisplayIndex([]Entry{{ID: "publisher/old", Name: "Old Model"}}, []Entry{{ID: "relay/present-m", CanonicalID: "publisher/old"}})}
	if got := leaked.Resolve("relay/present-m", ""); got.Name != "Old Model" {
		t.Fatalf("positive control did not activate historical alias: %+v", got)
	}
}
