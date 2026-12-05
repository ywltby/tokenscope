package modelid_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/modelid"
)

func TestIdentityEquivalentSpellingIsASCIIOnly(t *testing.T) {
	for _, raw := range []string{
		"claude-opus-5-5", "claude-opus-5.5", "Claude_Opus_5_5", "CLAUDE.OPUS.5.5", "claudeopus55",
	} {
		id := modelid.Parse(raw)
		if id.BaseKey() != "claudeopus55" || id.LeafKey() != id.BaseKey() ||
			id.IdentityKey() != id.BaseKey() || modelid.IdentityKey(raw) != id.BaseKey() {
			t.Fatalf("inconsistent keys for %q: %q %q %q", raw, id.BaseKey(), id.LeafKey(), id.IdentityKey())
		}
	}
	for _, tt := range []struct{ raw, fragment, structural string }{
		{"  Opus 5.5  ", "  opus 55  ", "opus 55"},
		{"\u3000-École.Ä_模型-α.1\u0085", "\u3000ÉcoleÄ模型α1\u0085", "ÉcoleÄ模型α1"},
		{"x\u00a0Y", "x\u00a0y", "x\u00a0y"},
		{"\x00G_P.T\x00", "\x00gpt\x00", "\x00gpt\x00"},
	} {
		if got := modelid.EquivalenceFragment(tt.raw); got != tt.fragment {
			t.Errorf("fragment %q = %q, want %q", tt.raw, got, tt.fragment)
		}
		if got := modelid.IdentityKey(tt.raw); got != tt.structural {
			t.Errorf("identity %q = %q, want %q", tt.raw, got, tt.structural)
		}
	}
}

func TestIdentityPreservesChannelAndVariantStructure(t *testing.T) {
	id := modelid.Parse("  Nano-GPT/qwen/Qwen3.8-27b:Thinking:FAST  ")
	if id.Raw() != "Nano-GPT/qwen/Qwen3.8-27b:Thinking:FAST" ||
		id.Leaf() != "Qwen3.8-27b:Thinking:FAST" || id.Base() != "Qwen3.8-27b" ||
		id.BaseKey() != "qwen3827b" || id.LeafKey() != "qwen3827b:thinking:fast" ||
		id.IdentityKey() != "nanogpt/qwen/qwen3827b:thinking:fast" {
		t.Fatal("raw channel or variant structure was lost")
	}
	if ns, ok := id.Namespace(); !ok || ns != "Nano-GPT/qwen" {
		t.Fatalf("namespace = %q, %t", ns, ok)
	}
	if variant, ok := id.Variant(); !ok || variant != "Thinking:FAST" {
		t.Fatalf("variant = %q, %t", variant, ok)
	}
	if key, ok := id.VariantKey(); !ok || key != "thinking:fast" {
		t.Fatalf("variant key = %q, %t", key, ok)
	}

	for _, tt := range []struct {
		raw, channel, variant, leaf string
		hasChannel, hasVariant      bool
	}{
		{"opus55", "", "", "opus55", false, false},
		{"opus55:", "", "", "opus55:", false, true},
		{"/opus55:", "", "", "opus55:", true, true},
		{"org:region/opus55", "org:region", "", "opus55", true, false},
		{"org//opus55:free", "org/", "free", "opus55:free", true, true},
		{"org/opus55:-._", "org", "-._", "opus55:", true, true},
	} {
		x := modelid.Parse(tt.raw)
		if ch, ok := x.Namespace(); ch != tt.channel || ok != tt.hasChannel {
			t.Errorf("%q channel = %q, %t", tt.raw, ch, ok)
		}
		if variant, ok := x.Variant(); variant != tt.variant || ok != tt.hasVariant {
			t.Errorf("%q variant = %q, %t", tt.raw, variant, ok)
		}
		if x.LeafKey() != tt.leaf {
			t.Errorf("%q leaf key = %q want %q", tt.raw, x.LeafKey(), tt.leaf)
		}
	}
	for _, raw := range []string{"", "\u3000", "-._", "---", "_", ".", "provider/---", "provider/-._:free", "/"} {
		if !modelid.Parse(raw).IsEmptyKey() {
			t.Errorf("expected empty base for %q", raw)
		}
	}
	if id := modelid.Parse("a-"); id.IsEmptyKey() || id.BaseKey() != "a" {
		t.Fatal("a trailing separator must not make a nonempty base unusable")
	}
}

func TestIdentityOnlyCutsAtExplicitRuneBoundaries(t *testing.T) {
	for _, tt := range []struct {
		raw, base, prefix string
		boundaries        []int
		n                 int
	}{
		{"opus55-20261010", "opus5520261010", "opus55", []int{6}, 6},
		{"gpt-50", "gpt50", "gpt", []int{3}, 3},
		{"gpt50", "gpt50", "gpt50", nil, 80},
		{"-opus--5_5-", "opus55", "opus5", []int{4, 5}, 5},
		{"项目.版本-1", "项目版本1", "项目版本", []int{2, 4}, 4},
		{"-🙂.한_語-", "🙂한語", "🙂", []int{1, 2}, 1},
	} {
		id := modelid.Parse(tt.raw)
		if id.BaseKey() != tt.base || !slices.Equal(id.Boundaries(), tt.boundaries) || id.BasePrefix(tt.n) != tt.prefix || id.BasePrefix(0) != "" {
			t.Errorf("%q base=%q boundaries=%v prefix=%q", tt.raw, id.BaseKey(), id.Boundaries(), id.BasePrefix(tt.n))
		}
	}
}

func TestCoverageIdentityConfirmsOnlyUniqueAdmittedPriceLeaf(t *testing.T) {
	keys := modelid.NewCoverageIdentity([]string{"anthropic/claude-opus-4-7", "Anthropic/Claude_Opus_4.7", "vendor/example:Thinking", "bad/-._"})
	for _, tt := range []struct{ raw, want string }{
		{"Claude_Opus_4.7", "anthropic/claudeopus47"},
		{"anthropic/claudeopus47", "anthropic/claudeopus47"},
		{"claude-opus-4-7-20261101", "claudeopus4720261101"},
		{"claude-opus-4-7:free", "claudeopus47:free"},
		{"claude-opus-4-7:", "claudeopus47:"},
		{"zenmux/claude-opus-4-7", "zenmux/claudeopus47"},
		{"/claude-opus-4-7", "/claudeopus47"},
		{"example:Thinking", "vendor/example:thinking"},
		{"example:free", "example:free"},
		{"example", "example"},
		{"provider/---", "provider/"},
		{"---", ""},
	} {
		if got := keys.CanonicalIdentityKey(tt.raw); got != tt.want || keys.CanonicalIdentityKey(got) != got {
			t.Errorf("coverage for %q = %q, want %q and idempotent", tt.raw, got, tt.want)
		}
	}
	ambiguous := modelid.NewCoverageIdentity([]string{"anthropic/claude-opus-4-7", "mirror/claude-opus-4-7"})
	for _, raw := range []string{"claude-opus-4-7", "anthropic/claude-opus-4-7", "mirror/claude-opus-4-7"} {
		if got := ambiguous.CanonicalIdentityKey(raw); got != modelid.IdentityKey(raw) {
			t.Errorf("ambiguous %q merged to %q", raw, got)
		}
	}
}

func TestCoverageAliasPrecedesCatalogAndNeverUsesStatsRelations(t *testing.T) {
	all := []string{"anthropic/claude-fable-5.2", "tencent/hy3", "tencent/hy3:free"}
	for i := range 23 {
		all = append(all, fmt.Sprintf("channel%d/claude-fable-5.2", i))
	}
	reversed := slices.Clone(all)
	slices.Reverse(reversed)
	var offline modelid.CoverageIdentity
	for _, cov := range []modelid.CoverageIdentity{
		offline, modelid.NewCoverageIdentity(all), modelid.NewCoverageIdentity(reversed), modelid.NewCoverageIdentity(reversed[:4]),
	} {
		for _, raw := range []string{"claude-fable-5-2", "Claude_Fable_5.2", "anthropic/claude-fable-5.2"} {
			if got := cov.CanonicalIdentityKey(raw); got != "anthropic/claudefable52" {
				t.Errorf("confirmed alias %q = %q", raw, got)
			}
		}
		for _, raw := range []string{
			"claude-fable-5-2:free", "claude-fable-5-2:thinking", "claude-fable-5-2:", "claude-fable-5-2-20261101",
			"zenmux/claude-fable-5-2", "claude-fable-5.3", "tencent/hy3:free",
		} {
			if got := cov.CanonicalIdentityKey(raw); got != modelid.IdentityKey(raw) {
				t.Errorf("out-of-scope alias %q = %q", raw, got)
			}
		}
	}
	for _, restricted := range []string{"claudeopus47", "anthropic/claudeopus47", "hy3", "tencent/hy3:free"} {
		if got := offline.CanonicalIdentityKey(restricted); got != restricted {
			t.Errorf("statistics-only alias entered cover identity: %s became %s", restricted, got)
		}
		if got, ok := modelid.ConfirmedCoverageBase(restricted); ok || got != "" {
			t.Errorf("statistics-only alias entered confirmed coverage table: %s became %s", restricted, got)
		}
	}
	if got, ok := modelid.ConfirmedCoverageBase("anthropic/claudefable52"); !ok || got != "anthropic/claudefable52" {
		t.Fatal("statistics layer cannot see self key of shared Fable coverage evidence")
	}
}
