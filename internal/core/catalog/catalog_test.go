package catalog

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestOfficialIDCannotBeRetargeted(t *testing.T) {
	const own = "deepseek/deepseek-v4-flash"
	const dated = "deepseek/deepseek-v4.1-flash-1017"
	or := available(Entry{ID: own, Name: "DeepSeek: DeepSeek V4 Flash 0423"})
	for _, md := range []Snapshot{{}, available(
		Entry{ID: "DeepSeek/DeepSeek_V4.Flash", CanonicalID: dated},
		Entry{ID: "openrouter/" + own, CanonicalID: dated},
	)} {
		c := FromSnapshots(md, or)
		for _, raw := range []string{own, "DeepSeek-V4-Flash", "openrouter/" + own, "group/deepseek-v4-flash"} {
			if r := c.Resolve(raw, ""); r.CanonicalID != own || r.Name != "DeepSeek V4 Flash" {
				t.Errorf("%s: %+v", raw, r)
			}
		}
	}
}

func TestCanonicalModelKeyRejectsAmbiguousPublishers(t *testing.T) {
	c := &NameCatalog{embedded: portSyntheticDisplayIndex([]Entry{
		{ID: "a/demo-1", Name: "Demo"}, {ID: "b/demo_1", Name: "Demo"},
	}, nil)}
	for _, key := range []string{"demo1", "relay/demo1", "outer/relay/demo1"} {
		if got, ok := c.CanonicalModelKey(key); ok {
			t.Errorf("ambiguous %q merged into %q", key, got)
		}
	}
	if got, ok := c.CanonicalModelKey("outer/a/demo1"); !ok || got != "a/demo1" {
		t.Fatalf("lost qualified publisher: %q", got)
	}
}

func TestFreeTierGroupingRequiresSameVersionCatalogEvidence(t *testing.T) {
	for raw, want := range map[string]string{
		"hy4flashfree":            "tencent/hy4flash",
		"opencode/hy4flashfree":   "tencent/hy4flash",
		"opencodego/hy4flashfree": "tencent/hy4flash",
		"kenari/hy4flash:free":    "tencent/hy4flash",
		"step5previewfree":        "stepfun/step5preview",
	} {
		if got, ok := Offline().CanonicalModelKey(raw); !ok || got != want {
			t.Errorf("%s resolved to %q, want %q", raw, got, want)
		}
	}
	for _, key := range []string{
		"hy41flashfree", "hy4free", "hy4flash:thinking", "hy4flash:free:free",
		"other/hy4flashfree", "~dynamic/hy4flashfree", "other//hy4flashfree",
		"opencode/deepseekv41flashfree", "deepseekv4flashfree",
	} {
		if got, ok := Offline().CanonicalModelKey(key); ok {
			t.Errorf("unverified version or channel %q joined %q", key, got)
		}
	}
	// A display label cannot resolve conflicting publisher identities.
	c := &NameCatalog{embedded: portSyntheticDisplayIndex([]Entry{
		{ID: "a/demo", Name: "Demo"}, {ID: "b/demo", Name: "Demo"},
	}, []Entry{
		{ID: "one/demo-free", CanonicalID: "a/demo"},
		{ID: "two/demo-free", CanonicalID: "b/demo"},
	})}
	if got, ok := c.CanonicalModelKey("demofree"); ok {
		t.Fatalf("ambiguous free alias joined %q", got)
	}
	conflict := available(Entry{ID: "opencode/hy4-flash-free", CanonicalID: "other/hy4-flash"})
	for _, key := range []string{"hy4flashfree", "opencode/hy4flashfree"} {
		if got, ok := FromSnapshots(conflict, Snapshot{}).CanonicalModelKey(key); ok {
			t.Errorf("conflict for %q joined %q", key, got)
		}
	}
}

func TestEmbeddedFrozenCatalog(t *testing.T) {
	const sha = "74dea527b3a4887ade168483b683e796ea151d2307a1ce4ace2f05d0b2f40632"
	if got := fmt.Sprintf("%x", sha256.Sum256(embeddedCatalogJSON)); got != sha || len(embeddedCatalogJSON) != 987553 {
		t.Fatalf("frozen catalog size/hash = %d/%s", len(embeddedCatalogJSON), got)
	}
	var frozen struct {
		Models, Aliases []json.RawMessage
	}
	if err := json.Unmarshal(embeddedCatalogJSON, &frozen); err != nil || len(frozen.Models) != 648 || len(frozen.Aliases) != 8687 {
		t.Fatalf("embedded artifact models=%d aliases=%d error=%v", len(frozen.Models), len(frozen.Aliases), err)
	}
	if a, b := Offline(), Offline(); a.embedded != b.embedded || a.RetainedBytes() != 0 {
		t.Fatal("immutable embedded catalog should be shared, never charged per snapshot")
	}
	c := Offline()
	for _, tc := range []struct{ raw, name, canonical string }{
		{" claude-opus-5.5 ", "Claude Opus 5.5", "anthropic/claude-opus-5-5"},
		{"ANTHROPIC/Claude_Opus_5_5", "Claude Opus 5.5", "anthropic/claude-opus-5-5"},
		{"openrouter/z-ai/glm-5-2", "GLM-5.2", "zhipuai/glm-5.2"},
		{"tencent-token-plan/glm-5-2", "GLM-5.2", "zhipuai/glm-5.2"},
		{"commandcode-plan/deepseek/deepseek-v4.1-flash", "DeepSeek V4.1 Flash", "deepseek/deepseek-v4.1-flash"},
	} {
		got := c.Resolve(tc.raw, "")
		want := Resolution{tc.name, tc.canonical, "models.json", ResolvedCatalog, Matched, UnavailableNotSynced}
		if got != want {
			t.Errorf("%q: %+v, want %+v", tc.raw, got, want)
		}
	}
	if own, ok := c.OwnCatalogName("openrouter/z-ai/glm-5.2"); ok || own != "" {
		t.Errorf("OwnCatalogName followed an alias: %q/%t", own, ok)
	}
	got := c.Resolve("anthropic/claude-opus-5.5", "zhipuai/glm-5.2")
	if got.Name != "Claude Opus 5.5" || got.CanonicalID != "anthropic/claude-opus-5-5" {
		t.Errorf("confirmed statistics base overrode canonical model's own name: %+v", got)
	}
}

func TestBareDN18SeparatesImplicitSelfIDFromRealConflicts(t *testing.T) {
	md := available(Entry{ID: "anthropic/claude-opus-5.5", Name: "Synthetic MD"})
	or := available(Entry{ID: "synthetic/claude-opus-5.5", Name: "Unrelated Channel"})
	if got := FromSnapshots(md, or).Resolve("claude-opus-5-5", ""); got.Name != "Claude Opus 5.5" || got.Reason != ResolvedCatalog || got.ModelsDevStatus != Matched || got.OpenRouterStatus != CheckedNoMatch {
		t.Errorf("implicit same-leaf ID manufactured a conflict or replaced verified name: %+v", got)
	}
	md.Entries = append(md.Entries, Entry{ID: "openrouter/synthetic/claude-opus-5.5", CanonicalID: "another/claude-opus-5.5"})
	for _, pair := range [][2]Snapshot{
		{md, or},
		{available(Entry{ID: "a/ts-noncatalog-m", Name: "MD M"}), available(Entry{ID: "b/ts-noncatalog-m", Name: "OR M"})},
	} {
		q := "claude-opus-5-5"
		if pair[0].Entries[0].ID != md.Entries[0].ID {
			q = "ts-noncatalog-m"
		}
		got := FromSnapshots(pair[0], pair[1]).Resolve(q, "")
		if got != (Resolution{"", "", "none", ConflictingSources, AmbiguousOrConflict, AmbiguousOrConflict}) {
			t.Errorf("real explicit/weak-only cross-source conflict suppressed: %q %+v", q, got)
		}
	}
}

func TestDualSourcePriorityAndNoPrefixOrVariantBorrowing(t *testing.T) {
	md := available(
		Entry{ID: "v/ts-both", Name: " Official MD "},
		Entry{ID: "v/ts-copy-id", Name: "ts-copy-id"},
		Entry{ID: "v/ts-unnamed"},
		Entry{ID: "v/ts-claimed", Name: "Verified MD"},
		Entry{ID: "openrouter/z/ts-claimed", CanonicalID: "v/ts-claimed"},
		Entry{ID: "v/ts-roman-Ⅳ", Name: "ts-roman-Ⅳ"},
		Entry{ID: "v/ts-open-aliased"},
		Entry{ID: "openrouter/z/ts-open-aliased", CanonicalID: "v/ts-open-aliased"},
	)
	or := available(
		Entry{ID: "v/ts-both", Name: "OR Candidate"},
		Entry{ID: "v/ts-copy-id", Name: "OR Formal"},
		Entry{ID: "v/ts-unnamed", Name: "OR Name-Only"},
		Entry{ID: "z/ts-claimed", Name: "OR Labeled Channel"},
		Entry{ID: "~router/ts-both", Name: "Router Pointer"},
		Entry{ID: "v/ts-free:free", Name: "Free Variant"},
		Entry{ID: "v/ts-roman-Ⅳ", Name: "OR Roman"},
		Entry{ID: "v/ts-open-aliased", Name: "ts-open-aliased"},
		Entry{ID: "z/ts-open-aliased", Name: "Verified OR Formal Alias"},
	)
	c := FromSnapshots(md, or)
	for _, tc := range []struct {
		query, name, canonical, source string
		reason                         DisplayNameReason
		md, or                         SourceLookupStatus
	}{
		{"ts-both", "Official MD", "v/tsboth", "models.dev-snapshot", ResolvedSnapshot, Matched, Matched},
		{"ts-copy-id", "OR Formal", "v/tscopyid", "openrouter-snapshot", ResolvedOpenRouter, Matched, Matched},
		{"v/ts-unnamed", "OR Name-Only", "v/tsunnamed", "openrouter-snapshot", ResolvedOpenRouter, CheckedNoMatch, Matched},
		{"ts-claimed", "Verified MD", "v/tsclaimed", "models.dev-snapshot", ResolvedSnapshot, Matched, Matched},
		{"openrouter/z/ts-claimed", "Verified MD", "v/tsclaimed", "models.dev-snapshot", ResolvedSnapshot, Matched, Matched},
		{"~router/ts-both", "Router Pointer", "~router/tsboth", "openrouter-snapshot", ResolvedOpenRouter, CheckedNoMatch, Matched},
		{"ts-free:free", "Free Variant", "v/tsfree:free", "openrouter-snapshot", ResolvedOpenRouter, CheckedNoMatch, Matched},
		{"ts-roman-Ⅳ", "ts-roman-Ⅳ", "v/tsromanⅣ", "models.dev-snapshot", ResolvedSnapshot, Matched, Matched},
		{"z/ts-open-aliased", "Verified OR Formal Alias", "v/tsopenaliased", "openrouter-snapshot", ResolvedOpenRouter, CheckedNoMatch, Matched},
		{"ts-open-aliased", "Verified OR Formal Alias", "v/tsopenaliased", "openrouter-snapshot", ResolvedOpenRouter, CheckedNoMatch, Matched},
	} {
		got := c.Resolve(tc.query, "")
		if want := (Resolution{tc.name, tc.canonical, tc.source, tc.reason, tc.md, tc.or}); got != want {
			t.Errorf("%s: %+v, want %+v", tc.query, got, want)
		}
	}
	for _, q := range []string{"other/ts-both", "ts-both-preview", "ts-both-20261203", "ts-both:free", "ts-free", "v/ts-free", "ts-bot"} {
		if got := c.Resolve(q, ""); got.Name != "" {
			t.Errorf("%q improperly borrowed name across identity boundary: %+v", q, got)
		}
	}
	if c.RetainedBytes() == 0 {
		t.Fatal("snapshot-owned names and IDs were not included in retained bytes")
	}
}

func TestAvailabilityAndUnknownAgentPlaceholderAreIndependent(t *testing.T) {
	md := available(Entry{ID: "placeholder-witness/unknown", Name: "Real Name in Synthetic Snapshot"})
	c := FromSnapshots(md, Snapshot{Availability: LoadFailed})
	for _, tc := range []struct {
		c              *NameCatalog
		raw, canonical string
		reason         DisplayNameReason
		md, or         SourceLookupStatus
	}{
		{Offline(), "not-in-frozen", "", SourceUnavailable, UnavailableNotSynced, UnavailableNotSynced},
		{c, "not-in-frozen", "", SourceUnavailable, CheckedNoMatch, UnavailableLoadFailed},
		{FromSnapshots(available(), available()), "not-in-frozen", "", NoIdentityEvidence, CheckedNoMatch, CheckedNoMatch},
		{FromSnapshots(available(), available()), "fake/ts-deliberate-miss", "fake/tsdeliberatemiss", NoTrustedName, CheckedNoMatch, CheckedNoMatch},
		{FromSnapshots(available(Entry{ID: "fake/ts-there-but-unnamed"}), available()), "ts-there-but-unnamed", "fake/tstherebutunnamed", NoTrustedName, CheckedNoMatch, CheckedNoMatch},
		{c, "fake/---", "", EmptyKey, CheckedNoMatch, UnavailableLoadFailed},
	} {
		got := tc.c.Resolve(tc.raw, "")
		if want := (Resolution{"", tc.canonical, "none", tc.reason, tc.md, tc.or}); got != want {
			t.Errorf("resolve %q: %+v, want %+v", tc.raw, got, want)
		}
	}
	const legitimate = "Real Name in Synthetic Snapshot"
	if got := c.Resolve(" unknown ", ""); got.Name != legitimate {
		t.Fatalf("generic resolver failed to resolve legitimate model named unknown: %+v", got)
	}
	if got, ok := c.NameForAgent(model.DeepSeekHarness, "unknown", ""); got != "" || ok {
		t.Fatalf("DeepSeek Harness placeholder borrowed display name %q/%t", got, ok)
	}
	if got, ok := c.NameForAgent(model.AntigravityCLI, "  UnKnoWN ", ""); got != "" || ok {
		t.Fatalf("Antigravity placeholder borrowed display name %q/%t", got, ok)
	}
	if got, ok := c.NameForAgent(model.AntigravityCLI, "placeholder-witness/unknown", ""); got != legitimate || !ok {
		t.Errorf("full legitimate OR/MD ID treated as placeholder: %q/%t", got, ok)
	}
	if got, ok := c.NameForAgent(model.ClaudeCode, "UNKNOWN", ""); got != legitimate || !ok {
		t.Errorf("Antigravity sentinel rule leaked to another source: %q/%t", got, ok)
	}
}

func TestIntraSourceConflictAndShuffleDontUseFirstRow(t *testing.T) {
	md := available(
		Entry{ID: "v/ts-clash", Name: "First Name"},
		Entry{ID: "v/TS_Clash", Name: "Second Name"},
		Entry{ID: "a/ts-ambiguous", Name: "A"},
		Entry{ID: "b/ts-ambiguous", Name: "B"},
		Entry{ID: "v/ts-competing-claim", Name: "Raw Self", CanonicalID: "a/ts-a"},
		Entry{ID: "v/ts-competing-claim", CanonicalID: "b/ts-b"},
		Entry{ID: "v/ts-competing-claim", CanonicalID: "a/ts-a"},
	)
	or := available(
		Entry{ID: "v/ts-clash", Name: "Router Cannot Override Conflict"},
		Entry{ID: "o/ts-or-clash", Name: "One"},
		Entry{ID: "o/TS_OR_CLASH", Name: "Two"},
	)
	first := FromSnapshots(md, or)
	slices.Reverse(md.Entries)
	slices.Reverse(or.Entries)
	second := FromSnapshots(md, or)
	for _, tc := range []struct {
		raw  string
		want Resolution
	}{
		{"ts-clash", Resolution{"", "", "none", ConflictingNames, AmbiguousOrConflict, Matched}},
		{"ts-or-clash", Resolution{"", "", "none", ConflictingNames, CheckedNoMatch, AmbiguousOrConflict}},
		{"ts-ambiguous", Resolution{"", "", "none", AmbiguousIdentity, AmbiguousOrConflict, CheckedNoMatch}},
		{"ts-competing-claim", Resolution{"Raw Self", "v/tscompetingclaim", "models.dev-snapshot", ResolvedSnapshot, Matched, CheckedNoMatch}},
		{"b/ts-ambiguous", Resolution{"B", "b/tsambiguous", "models.dev-snapshot", ResolvedSnapshot, Matched, CheckedNoMatch}},
	} {
		a, b := first.Resolve(tc.raw, ""), second.Resolve(tc.raw, "")
		if a != tc.want || b != tc.want {
			t.Errorf("resolve %q: got %+v / shuffled %+v, want %+v", tc.raw, a, b, tc.want)
		}
	}
}

func available(entries ...Entry) Snapshot {
	return Snapshot{Availability: Available, Entries: entries}
}
