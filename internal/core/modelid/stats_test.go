package modelid_test

import (
	"slices"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/modelid"
)

func TestStatsGroupingFixedAliasesDoNotChangeCoverageKeys(t *testing.T) {
	var offline modelid.StatsGrouping
	coverage := modelid.NewCoverageIdentity(nil)
	for _, tt := range []struct {
		raw, statsKey, coverageKey string
		confirmed                  bool
	}{
		{" HY-3 ", "tencent/hy3", "hy3", true},
		{"Tencent/hy3", "tencent/hy3", "tencent/hy3", true},
		{"Tencent/HY3:F.R_E-E", "tencent/hy3", "tencent/hy3:free", true},
		{"Claude-Opus-4.7", "anthropic/claudeopus47", "claudeopus47", true},
		{"Anthropic/Claude-Opus-4.7", "anthropic/claudeopus47", "anthropic/claudeopus47", true},
		{"Claude_fable-5.2", "anthropic/claudefable52", "anthropic/claudefable52", true},
		{"anthropic/claude-fable-5-2", "anthropic/claudefable52", "anthropic/claudefable52", true},
		{"Claude_fable-5.2:free", "claudefable52:free", "claudefable52:free", false},
		{"mirror/claude-opus-4-7", "mirror/claudeopus47", "mirror/claudeopus47", false},
		{"tencent/hy3:thinking", "tencent/hy3:thinking", "tencent/hy3:thinking", false},
		{"claude-opus-4-7-20261101", "claudeopus4720261101", "claudeopus4720261101", false},
		{"provider/---", "provider/", "provider/", false},
	} {
		key := offline.KeyFor(tt.raw)
		base, ok := offline.ConfirmedBaseFor(tt.raw)
		if key != tt.statsKey || ok != tt.confirmed || (ok && base != tt.statsKey) || (!ok && base != "") {
			t.Errorf("stats for %q = key %q, confirmed %q/%t; want %q, %t", tt.raw, key, base, ok, tt.statsKey, tt.confirmed)
		}
		if got := coverage.CanonicalIdentityKey(tt.raw); got != tt.coverageKey {
			t.Errorf("coverage for %q = %q, want %q", tt.raw, got, tt.coverageKey)
		}
		if offline.KeyFor(key) != key {
			t.Errorf("statistics key %q for %q is not idempotent", key, tt.raw)
		}
	}
	if got := offline.AliasesTo("tencent/hy3"); len(got) != 0 {
		t.Fatalf("fixed aliases must not become dynamic catalog-name candidates: %q", got)
	}
	if n, err := offline.RetainedBytes(); n != 0 || err != nil {
		t.Fatalf("static aliases should not retain per-query entries: %d, %v", n, err)
	}
}

func TestStatsGroupingExplicitSnapshotRulesAndProjection(t *testing.T) {
	const base = "google/gemma-4-26B-A4B-it"
	const normalized = "google/gemma426ba4bit"
	relations := []modelid.StatsRelation{
		{ID: "openrouter/" + base, CanonicalModelID: base},
		{ID: "openrouter/" + base + ":FR_E-E", CanonicalModelID: base},
		{ID: "deepinfra/" + base, CanonicalModelID: base},
		{ID: "OpenRouter/other/" + "gemma-4-26b-a4b-it", CanonicalModelID: base},
		{ID: "openrouter/gemma-4-26b-a4b-it", CanonicalModelID: base},
		{ID: "other/gemma-4-26b-a4b-it"},
		{ID: "mirror/gemma-4-26b-a4b-it:", CanonicalModelID: base},
		{ID: "mirror/gemma-4-26b-a4b-it:thinking", CanonicalModelID: base},
		{ID: "mirror/gemma-4-26b-a4b-it-preview", CanonicalModelID: base},
		{ID: "mirror/gemma-4-26b-a4b-it-20261101", CanonicalModelID: base},
		{ID: "bad1/gemma-4-26b-a4b-it", CanonicalModelID: "gemma-4-26b-a4b-it"},
		{ID: "bad2/gemma-4-26b-a4b-it", CanonicalModelID: "/gemma-4-26b-a4b-it"},
		{ID: "bad3/gemma-4-26b-a4b-it", CanonicalModelID: "catalog/google/gemma-4-26b-a4b-it"},
		{ID: "bad4/gemma-4-26b-a4b-it", CanonicalModelID: "google:version/gemma-4-26b-a4b-it"},
		{ID: "bad5/gemma-4-26b-a4b-it", CanonicalModelID: base + ":"},
		{ID: "bad6/gemma-4-26b-a4b-it", CanonicalModelID: base + ":free"},
		{ID: "/gemma-4-26b-a4b-it", CanonicalModelID: base},
		{ID: "gemma-4-26b-a4b-it", CanonicalModelID: base},
		{ID: "bad7/---", CanonicalModelID: "google/_._"},
	}
	stats := modelid.NewStatsGrouping(relations)
	for _, alias := range []string{
		"openrouter/" + base, base + ":free", "openrouter/" + base + ":free", "deepinfra/" + base,
		"OpenRouter/other/gemma-4-26b-a4b-it", "openrouter/gemma-4-26b-a4b-it",
	} {
		target, ok := stats.ConfirmedBaseFor(alias)
		if key := stats.KeyFor(alias); key != normalized || !ok || target != normalized {
			t.Errorf("explicit relation for %q got key %q, confirmed %q/%t", alias, key, target, ok)
		}
	}
	for _, onlyOwn := range []string{
		base, "gemma-4-26b-a4b-it", "other/gemma-4-26b-a4b-it", "/gemma-4-26b-a4b-it",
		"mirror/gemma-4-26b-a4b-it:", "mirror/gemma-4-26b-a4b-it:thinking", "mirror/gemma-4-26b-a4b-it-preview",
		"mirror/gemma-4-26b-a4b-it-20261101", "bad1/gemma-4-26b-a4b-it", "bad2/gemma-4-26b-a4b-it",
		"bad3/gemma-4-26b-a4b-it", "bad4/gemma-4-26b-a4b-it", "bad5/gemma-4-26b-a4b-it", "bad6/gemma-4-26b-a4b-it", "bad7/---",
	} {
		if got := stats.KeyFor(onlyOwn); got != modelid.IdentityKey(onlyOwn) {
			t.Errorf("relation invented for %q: %q", onlyOwn, got)
		}
		if got, ok := stats.ConfirmedBaseFor(onlyOwn); got != "" || ok {
			t.Errorf("own identity is not a confirmed alias for %q: %q/%t", onlyOwn, got, ok)
		}
	}
	wantAliases := []string{
		"deepinfra/google/gemma426ba4bit", "google/gemma426ba4bit:free", "openrouter/gemma426ba4bit",
		"openrouter/google/gemma426ba4bit", "openrouter/google/gemma426ba4bit:free", "openrouter/other/gemma426ba4bit",
	}
	view := stats.AliasesTo(normalized)
	if !slices.Equal(view, wantAliases) {
		t.Fatalf("reverse alias set = %q, want %q", view, wantAliases)
	}
	view[0] = "tampered output"
	relations[0].CanonicalModelID = "other/gemma-4-26b-a4b-it"
	if !slices.Equal(stats.AliasesTo(normalized), wantAliases) || stats.KeyFor("openrouter/"+base) != normalized {
		t.Fatal("immutable grouping aliased caller-owned input or output slices")
	}
	coverage := modelid.NewCoverageIdentity([]string{base, "deepinfra/" + base, base + ":free"})
	if coverage.CanonicalIdentityKey(base+":free") != normalized+":free" || coverage.CanonicalIdentityKey("deepinfra/"+base) != "deepinfra/"+normalized {
		t.Fatal("catalog stats relations changed the pricing coverage identity")
	}
	if n, err := stats.RetainedBytes(); n < len(normalized)*len(wantAliases) || err != nil {
		t.Fatalf("retained heap did not account for independent alias/base strings: %d, %v", n, err)
	}
}

func TestStatsGroupingRejectsConflictsChainsCyclesAndProtectsFixedAlias(t *testing.T) {
	claims := []modelid.StatsRelation{
		{ID: "openrouter/demo/ambiguous:free", CanonicalModelID: "demo/ambiguous"},
		{ID: "openrouter/demo/am-biguous:free", CanonicalModelID: "other/ambiguous"},
		{ID: "openrouter/demo/chained:free", CanonicalModelID: "demo/chained"},
		{ID: "openrouter/demo/chained", CanonicalModelID: "other/chained"},
		{ID: "a/cycle", CanonicalModelID: "b/cycle"},
		{ID: "b/cycle", CanonicalModelID: "a/cycle"},
		{ID: "from/linked", CanonicalModelID: "to/linked"},
		{ID: "to/linked", CanonicalModelID: "target1/linked"},
		{ID: "to/link-ed", CanonicalModelID: "target2/linked"},
		{ID: "from/stable", CanonicalModelID: "target/stable"},
		{ID: "from/st-able", CanonicalModelID: "target/st-able"},
		{ID: "target/stable", CanonicalModelID: "target/stable"},
		{ID: "tencent/hy3:free", CanonicalModelID: "fiction/hy3"},
		{ID: "relay/hy3:free", CanonicalModelID: "tencent/hy3"},
	}
	for i := range 2 {
		stats := modelid.NewStatsGrouping(claims)
		for _, raw := range []string{
			"demo/ambiguous:free", "openrouter/demo/ambiguous:free", "demo/chained:free",
			"a/cycle", "b/cycle", "from/linked", "to/linked", "target/stable",
		} {
			base, ok := stats.ConfirmedBaseFor(raw)
			if key := stats.KeyFor(raw); base != "" || ok || key != modelid.IdentityKey(raw) {
				t.Errorf("iteration %d: ambiguous/chained/self %q was treated as confirmed: %q, %q/%t", i, raw, key, base, ok)
			}
		}
		for raw, want := range map[string]string{
			"demo/chained": "other/chained", "from/stable": "target/stable",
			"tencent/hy3:free": "tencent/hy3", "relay/hy3:free": "tencent/hy3",
		} {
			if got := stats.KeyFor(raw); got != want {
				t.Errorf("iteration %d: stable explicit relation %q = %q, want %q", i, raw, got, want)
			}
		}
		if got := stats.AliasesTo("tencent/hy3"); !slices.Equal(got, []string{"relay/hy3:free"}) {
			t.Errorf("iteration %d: reversed fixed and dynamic aliases got %q", i, got)
		}
		slices.Reverse(claims)
	}
}
