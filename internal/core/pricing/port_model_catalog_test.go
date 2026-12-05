package pricing

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/testutil"
)

type portPublishedModel struct {
	publisher, raw, name, base string
	rate                       int
}

// Keep source object order under fixture control. These synthetic input names
// are fixed ASCII model names with no escape characters.
func portModelRawCatalog(entries ...portPublishedModel) string {
	publishers := []string{}
	models := map[string][]string{}
	for _, e := range entries {
		if _, present := models[e.publisher]; !present {
			publishers = append(publishers, e.publisher)
		}
		fields := []string{fmt.Sprintf("{\"cost\":{\"input\":%d,\"output\":15}", e.rate)}
		if e.name != "" {
			fields = append(fields, fmt.Sprintf(",\"name\":%q", e.name))
		}
		if e.base != "" {
			fields = append(fields, fmt.Sprintf(",\"canonical_model_id\":%q", e.base))
		}
		models[e.publisher] = append(models[e.publisher], fmt.Sprintf("%q:%s}", e.raw, strings.Join(fields, "")))
	}
	parts := make([]string, 0, len(publishers))
	for _, p := range publishers {
		parts = append(parts, fmt.Sprintf("%q:{\"name\":%q,\"models\":{%s}}", p, p+" Provider", strings.Join(models[p], ",")))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func portCheckedModelDisplay(t *testing.T, p *Pricing, raw, name string) {
	t.Helper()
	got, ok := p.DisplayNameForAgent(model.ClaudeCode, raw)
	if got != name || ok != (name != "") {
		t.Errorf("%s display=%q/%t want %q", raw, got, ok, name)
	}
}

// model_identity_contract.rs:180,1113; trust demands matching full identity
// in both snapshots, not merely the same normalized leaf.
func TestPortModelPriceCatalogSourceAndOrderingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		md           []portPublishedModel
		orID, orName string
		want         map[string]string
	}{
		{"same_identity_modelsdev_precedes_router", []portPublishedModel{{"acme", "opus-5.5", "Trusted Model Name", "", 3}}, "acme/opus5.5", "Acme: Opus 5.5 OR", map[string]string{"opus55": "Trusted Model Name"}},
		{"independent_publishers_are_ambiguous_only_when_bare", []portPublishedModel{{"acme", "opus-5.5", "Trusted Model Name", "", 3}}, "alias/opus5.5", "Channel Alias", map[string]string{"opus55": "", "acme/opus-5.5": "Trusted Model Name", "alias/opus5.5": "Channel Alias"}},
		{"router_can_supply_unique_name_without_modelsdev", nil, "alias/opus5.5", "Channel Alias", map[string]string{"opus55": "Channel Alias"}},
		{"ambiguous_in_source_order", []portPublishedModel{{"acme", "opus-5.5", "Acme Name", "", 3}, {"beta", "opus55", "Beta Name", "", 5}}, "", "", map[string]string{"opus55": "", "acme/opus55": "Acme Name", "beta/opus55": "Beta Name"}},
		{"ambiguous_in_reverse_order", []portPublishedModel{{"beta", "opus55", "Beta Name", "", 5}, {"acme", "opus-5.5", "Acme Name", "", 3}}, "", "", map[string]string{"opus55": "", "acme/opus55": "Acme Name", "beta/opus55": "Beta Name"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			var paths SourcePaths
			if len(tc.md) > 0 {
				paths.ModelsDev = filepath.Join(root, "pricing-modelsdev.json")
				if _, err := modelsdev.SyncWithBody(paths.ModelsDev, []byte(portModelRawCatalog(tc.md...)), "t"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.orID != "" {
				paths.OpenRouter = filepath.Join(root, "pricing-openrouter.json")
				portWritePriceFile(t, paths.OpenRouter, fmt.Sprintf("{\"v\":2,\"synced_at\":\"t\",\"entries\":[{\"id\":%q,\"name\":%q,\"prompt\":0.000004,\"completion\":0.00002}]}", tc.orID, tc.orName))
			}
			p := Load(paths).Pricing
			for raw, name := range tc.want {
				portCheckedModelDisplay(t, p, raw, name)
			}
		})
	}
}

// model_identity_contract.rs:1052,1076,1151,1176. Price lookup uses
// boundary-prefix fallback, while display identity need not.
func TestPortModelPriceCatalogNameIsNotIdentityOrProvider(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	md := filepath.Join(dir, "pricing-modelsdev.json")
	candidates := []portPublishedModel{{"acme", "opus-5.5", "Shared Name", "", 3}, {"acme", "other-model", "Shared Name", "", 5}, {"acme", "legacy-x", "", "", 1}}
	if _, err := modelsdev.SyncWithBody(md, []byte(portModelRawCatalog(candidates...)), "t"); err != nil {
		t.Fatal(err)
	}
	snap, err := modelsdev.LoadSnapshot(md)
	if err != nil || snap == nil || snap.V != 4 || len(snap.Entries) != 3 {
		t.Fatalf("snapshot shape=%+v/%v", snap, err)
	}
	for _, e := range snap.Entries {
		switch e.ID {
		case "acme/opus-5.5", "acme/other-model":
			if e.Name == nil || *e.Name != "Shared Name" {
				t.Fatalf("wrong model name: %+v", e)
			}
		case "acme/legacy-x":
			if e.Name != nil {
				t.Fatalf("publisher name became a model name: %+v", e)
			}
		default:
			t.Fatalf("unexpected fixture ID %s", e.ID)
		}
	}
	p := Load(SourcePaths{ModelsDev: md}).Pricing
	portCheckedModelDisplay(t, p, "acme/opus55", "Shared Name")
	portCheckedModelDisplay(t, p, "acme/other_model", "Shared Name")
	portCheckedModelDisplay(t, p, "Opus_5.5", "Shared Name")
	portCheckedModelDisplay(t, p, "opus5.5-20261010", "")
	if modelid.Parse("acme/opus55").IdentityKey() == modelid.Parse("acme/other-model").IdentityKey() {
		t.Fatal("same display label collapsed distinct IDs")
	}
	used := model.TokenCounts{Input: 1_000_000}
	at := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ raw, cost string }{{"acme/opus55", "3"}, {"acme/other-model", "5"}, {"opus5.5-20261010", "3"}} {
		est := p.Estimate(tc.raw, used, at)
		if est == nil || est.Cost.String() != tc.cost {
			t.Fatalf("pricing case %s = %+v", tc.raw, est)
		}
	}
	legacy := filepath.Join(dir, "legacy-modelsdev.json")
	portWritePriceFile(t, legacy, `{"v":3,"synced_at":"t","entries":[{"id":"acme/opus-5.5","name":"Acme Provider","input":3.0,"output":15.0}]}`)
	old, err := modelsdev.LoadSnapshot(legacy)
	if err != nil || old == nil || len(old.Entries) != 1 || old.Entries[0].Name != nil {
		t.Fatalf("legacy untrusted name = %+v/%v", old, err)
	}
	p = Load(SourcePaths{ModelsDev: legacy}).Pricing
	portCheckedModelDisplay(t, p, "opus55", "")
	if est := p.Estimate("opus55", used, at); est == nil || est.Cost.String() != "3" {
		t.Fatalf("legacy snapshot name rejection must not discard valid price: %+v", est)
	}
}

// model_identity_contract.rs:639. Only names with proven candidate identity
// may supply a publisher's otherwise missing/ID-copy name.
func TestPortModelPriceCatalogRequiresPerCandidateIdentity(t *testing.T) {
	leaf := "demo-identity-1"
	for _, tc := range []struct{ label, otherID, otherName, publisher, channel, want string }{
		{"different_candidate", "aaa", "Independent Model", leaf, "Verified Identity Name", "Verified Identity Name"},
		{"unverified_candidate", "aab", "Unverified Model", leaf, "Verified Identity Name", "Verified Identity Name"},
		{"id_copy_fallback", "aaa", "Independent Model", leaf, "", leaf},
		{"no_qualified_name", "aaa", "Independent Model", "", "", ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			md := filepath.Join(testutil.RecycledTempDir(t), "pricing-modelsdev.json")
			body := portModelRawCatalog(portPublishedModel{tc.otherID, leaf, tc.otherName, "", 3},
				portPublishedModel{"publisher", leaf, tc.publisher, "", 3},
				portPublishedModel{"known-relay", leaf, tc.channel, "publisher/" + leaf, 3})
			if _, err := modelsdev.SyncWithBody(md, []byte(body), "t"); err != nil {
				t.Fatal(err)
			}
			p := Load(SourcePaths{ModelsDev: md}).Pricing
			portCheckedModelDisplay(t, p, leaf, tc.want)
			portCheckedModelDisplay(t, p, "publisher/"+leaf, tc.want)
		})
	}
}

// model_identity_contract.rs:242,310,344,510,576,609,622. These individual
// publisher orders, variants, and fallback names are the baseline fixtures,
// wrapped in the production models.dev snapshot loader.
func TestPortModelPriceCatalogFormalVersionsAndOfflineFallback(t *testing.T) {
	const opus, opusName = "claude-opus-4-7", "Claude Opus 4.7"
	const sonnet, sonnetName = "claude-sonnet-4-6", "Claude Sonnet 4.6"
	formal := []portPublishedModel{
		{"302ai", opus, opus, "", 3}, {"302ai", sonnet, sonnet, "", 3}, {"302ai", "gpt-5.4", "gpt-5.4", "", 3},
		{"abacus", opus, opusName, "", 3}, {"abacus", sonnet, sonnetName, "", 3}, {"abacus", "gpt-5.4", "GPT-5.4", "", 3},
		{"anthropic", opus, opusName, "", 3}, {"anthropic", sonnet, sonnetName, "", 3}, {"openai", "gpt-5.4", "GPT-5.4", "", 3},
	}
	formalReversed := []portPublishedModel{
		{"openai", "gpt-5.4", "GPT-5.4", "", 3}, {"anthropic", opus, opusName, "", 3},
		{"abacus", opus, opusName, "", 3}, {"abacus", "gpt-5.4", "GPT-5.4", "", 3},
		{"302ai", opus, opus, "", 3}, {"302ai", "gpt-5.4", "gpt-5.4", "", 3},
	}
	reorderedName := []portPublishedModel{{"302ai", sonnet, sonnet, "", 3}, {"aimlapi", sonnet, "Claude 4.6 Sonnet", "", 3}, {"anthropic", sonnet, sonnetName, "", 3}}
	const fallback = "demo-official-fallback"
	for _, tc := range []struct {
		name string
		md   []portPublishedModel
		want map[string]string
	}{
		{"formal_under_same_identity_beats_id_copy", formal, map[string]string{opus: opusName, sonnet: sonnetName, "gpt-5.4": "GPT-5.4"}},
		{"formal_in_reverse_order_still_wins", formalReversed, map[string]string{opus: opusName, "gpt-5.4": "GPT-5.4"}},
		{"preview_and_dated_are_not_base", []portPublishedModel{{"anthropic", sonnet, sonnetName, "", 3}, {"anthropic", sonnet + "-preview", sonnetName + " Preview", "", 3}}, map[string]string{sonnet: sonnetName, sonnet + "-preview": sonnetName + " Preview", sonnet + "-20260101": ""}},
		{"publisher_word_order_is_not_identity_conflict", reorderedName, map[string]string{sonnet: sonnetName, "anthropic/" + sonnet: sonnetName}},
		{"publisher_word_order_in_reverse_listing", []portPublishedModel{reorderedName[2], reorderedName[1], reorderedName[0]}, map[string]string{sonnet: sonnetName}},
		{"official_before_earlier_relay_names", []portPublishedModel{{"aaa-relay", opus, "Relay Opus 4.7", "", 3}, {"302ai", opus, "Claude 4.7 Opus", "", 3}, {"anthropic", opus, opusName, "", 3}}, map[string]string{opus: opusName, "anthropic/" + opus: opusName}},
		{"confirmed_channel_fills_missing_official", []portPublishedModel{{"302ai", fallback, "Confirmed Channel Name", "fictional/" + fallback, 3}, {"anthropic", fallback, "", "", 3}}, map[string]string{fallback: "Confirmed Channel Name"}},
		{"namespace_is_not_shared_by_bare_id", []portPublishedModel{{"author-a", "demo-1", "Demo A One", "", 3}, {"author-b", "demo-1", "Demo B Two", "", 3}}, map[string]string{"demo-1": "", "author-a/demo-1": "Demo A One", "author-b/demo-1": "Demo B Two"}},
		{"short_id_copy_is_trusted_fallback", []portPublishedModel{{"302ai", "o3", "o3", "", 3}}, map[string]string{"o3": "o3"}},
		{"embedded_known_offline_others_not_invented", nil, map[string]string{opus: opusName, "gpt-6-astra-cc-format": "", "grok-4.6-build": "", "glm-5.2-x": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths SourcePaths
			if len(tc.md) > 0 {
				paths.ModelsDev = filepath.Join(testutil.RecycledTempDir(t), "pricing-modelsdev.json")
				if _, err := modelsdev.SyncWithBody(paths.ModelsDev, []byte(portModelRawCatalog(tc.md...)), "t"); err != nil {
					t.Fatal(err)
				}
			}
			p := Load(paths).Pricing
			for raw, name := range tc.want {
				portCheckedModelDisplay(t, p, raw, name)
			}
		})
	}
}
