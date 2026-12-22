package pricing

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/catalog"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func displaySyncMD(t *testing.T, path, body string) {
	t.Helper()
	if _, err := modelsdev.SyncWithBody(path, []byte(body), "2026-11-26T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
}

func TestRoutedModelIdentityBoundaries(t *testing.T) {
	const target = "deepseek/deepseek-v4.1-flash"
	const key = "deepseek/deepseekv41flash"
	p := New()
	p.catalog = catalog.FromSnapshots(catalog.Snapshot{Availability: catalog.Available, Entries: []catalog.Entry{
		{ID: "private/" + target, Name: "Private Model"},
		{ID: "different/" + target, CanonicalID: "other/deepseek-v4.1-flash"},
		{ID: "conflict/" + target, CanonicalID: target},
		{ID: "conflict/" + target, CanonicalID: "other/deepseek-v4.1-flash"},
	}}, catalog.Snapshot{})
	for _, prefix := range []string{"private/", "different/", "conflict/", "outer/private/", "~dynamic/", "outer//", "/"} {
		if got := p.StatsModelKey(prefix + target); got == key {
			t.Errorf("unsafe route %q joined %s", prefix, key)
		}
	}
	if got := p.StatsModelKey("relay/" + target); got != key {
		t.Fatalf("qualified route = %q", got)
	}
}

func displaySyncOR(t *testing.T, path, body string) openrouter.SyncReport {
	t.Helper()
	result, err := openrouter.SyncWithBody(path, []byte(body), "2026-11-26T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func displayReverse(t *testing.T, path, dest string) {
	t.Helper()
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(buf, &data); err != nil {
		t.Fatal(err)
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(data["entries"], &entries); err != nil || len(entries) < 2 {
		t.Fatalf("reverse needs distinct rows: %v %d", err, len(entries))
	}
	slices.Reverse(entries)
	data["entries"], err = json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	buf, err = json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	portWritePriceFile(t, dest, string(buf))
}

func displayResolution(t *testing.T, p *Pricing, raw, name string, reason catalog.DisplayNameReason, md, or catalog.SourceLookupStatus) catalog.Resolution {
	t.Helper()
	got := p.DisplayNameResolutionFor(raw)
	if got.Name != name || got.Reason != reason || md != "" && got.ModelsDevStatus != md || or != "" && got.OpenRouterStatus != or {
		t.Errorf("%q resolution %+v, want %q %q (%q, %q)", raw, got, name, reason, md, or)
	}
	return got
}

// model_display_name_catalog.rs:40/66/98/127.
func TestPortDisplayCatalogCrowdedChannelsAndNameOnly(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	path := filepath.Join(dir, "modelsdev.json")
	var many []portPublishedModel
	for i := 0; i < 52; i++ {
		many = append(many, portPublishedModel{fmt.Sprintf("channel-%02d", i), "claude-opus-4-8", "Claude Opus 4.8", "", 3})
	}
	many = append(many, portPublishedModel{"anthropic", "claude-opus-4-8", "Claude Opus 4.8", "", 3})
	displaySyncMD(t, path, portModelRawCatalog(many...))
	p := Load(SourcePaths{ModelsDev: path}).Pricing
	for _, raw := range []string{"claude-opus-4-8", "anthropic/claude-opus-4-8"} {
		portCheckedModelDisplay(t, p, raw, "Claude Opus 4.8")
	}
	displaySyncMD(t, path, portModelRawCatalog(
		portPublishedModel{"zzz-channel", "demo-multi-1", "Demo Multi One", "", 1},
		portPublishedModel{"aaa-channel", "demo-multi-1", "Channel Alias", "", 1},
		portPublishedModel{"publisher", "demo-multi-1", "Demo Multi One", "publisher/demo-multi-1", 1},
	))
	p = Load(SourcePaths{ModelsDev: path}).Pricing
	portCheckedModelDisplay(t, p, "demo-multi-1", "Demo Multi One")
	portCheckedModelDisplay(t, p, "publisher/demo-multi-1", "Demo Multi One")
	portCheckedModelDisplay(t, p, "aaa-channel/demo-multi-1", "Channel Alias")
	displaySyncMD(t, path, `{"publisher":{"models":{"no-cost-model":{"name":"No Cost Model"}}}}`)
	p = Load(SourcePaths{ModelsDev: path}).Pricing
	portCheckedModelDisplay(t, p, "no-cost-model", "No Cost Model")
	if p.ExternalResolvableCount() != 0 || p.ModelsDevResolvableCount() != 0 ||
		p.Estimate("no-cost-model", model.TokenCounts{Input: 1000}, time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)) != nil {
		t.Fatal("name-only models.dev model turned into a price")
	}
	displaySyncMD(t, path, portModelRawCatalog(portPublishedModel{"author-a", "demo-x", "Demo A One", "", 1}, portPublishedModel{"author-b", "demo-x", "Demo B Two", "", 1}))
	dest := filepath.Join(dir, "reversed.json")
	displayReverse(t, path, dest)
	for _, file := range []string{path, dest} {
		p = Load(SourcePaths{ModelsDev: file}).Pricing
		portCheckedModelDisplay(t, p, "demo-x", "")
		portCheckedModelDisplay(t, p, "author-a/demo-x", "Demo A One")
		portCheckedModelDisplay(t, p, "author-b/demo-x", "Demo B Two")
	}
}

// model_display_name_catalog.rs:170/190/307/322/368/422.
func TestPortDisplayCatalogHistoricalAndFormalNames(t *testing.T) {
	p := Load(SourcePaths{}).Pricing
	for _, line := range strings.Split(strings.TrimSpace(`
deepseek-v4-flash|DeepSeek V4 Flash
deepseek-v4-flash-0731|DeepSeek V4 Flash 0731
deepseek-v4.1-flash|DeepSeek V4.1 Flash
deepseek-v4.1-flash-1017|DeepSeek V4.1 Flash 1017
deepseek-v4-pro|DeepSeek V4 Pro
gpt-5.3-codex-spark|GPT-5.3 Codex Spark
deepseek/deepseek-v4-flash|DeepSeek V4 Flash
deepseek/deepseek-v4-pro|DeepSeek V4 Pro
deepseek/deepseek-v4-flash-vision-exp|DeepSeek V4 Flash Vision Exp
moonshotai/kimi-k2.7-code-highspeed|Kimi K2.7 Code Highspeed
deepseek-v4-flash-vision-exp|DeepSeek V4 Flash Vision Exp
kimi-k2.7-code-highspeed|Kimi K2.7 Code Highspeed
deepseek/deepseek-v4-flash-0731|DeepSeek V4 Flash 0731
deepseek/deepseek-v4-pro-0813|DeepSeek V4 Pro 0813
deepseek/deepseek-v4.1-flash-1017|DeepSeek V4.1 Flash 1017
deepseek-v4-pro-0813|DeepSeek V4 Pro 0813
opencode/deepseek-v4-flash|DeepSeek V4 Flash 0731
minimax-m2|MiniMax-M2
Qwen2.5-7B-Instruct-Turbo|Qwen2.5 7B Instruct
Qwen3-235B-A22B-Instruct-2507-tput|Qwen3 235B-A22B Instruct 2507
databricks-claude-sonnet-4|Claude Sonnet 4
databricks-gemini-2-5-flash|Gemini 2.5 Flash
databricks-gemini-2-5-pro|Gemini 2.5 Pro
databricks-gemini-3-pro|Gemini 3 Pro Preview
databricks-kimi-k2-7-code|Kimi K2.7 Code
doubao-seed-1-6-251015|Seed 1.6
doubao-seed-1-6-flash-250828|Seed 1.6 Flash
doubao-seed-1-8-251228|Seed 1.8
mimo-v2-tts|MiMo-V2-TTS
mimo-v2.5-tts|MiMo-V2.5-TTS
mimo-v2.5-tts-voiceclone|MiMo-V2.5-TTS-VoiceClone
mimo-v2.5-tts-voicedesign|MiMo-V2.5-TTS-VoiceDesign
gemini-4-argon@us|Gemini 4 Argon
gemma327b|Gemma 3 27B IT
databricks/databricks-gemini-3-1-flash-lite|Gemini 3.1 Flash Lite
fireworks-ai/accounts/fireworks/routers/kimi-latest|Kimi K3.1 Pro
cohere/north-mini-code-1.0|North Mini Code
cohere/north-small-translate-1.0|North Small Translate
reflection/Beam-1.0-501B-A23B|Beam 1.0 501B A23B
`), "\n") {
		raw, name, _ := strings.Cut(line, "|")
		got := displayResolution(t, p, raw, name, catalog.ResolvedCatalog, "", "")
		if got.Source != "models.json" {
			t.Errorf("%q source=%q, want bundled models.json", raw, got.Source)
		}
	}
	portCheckedModelDisplay(t, p, "gpt-6-astra-cc-format", "")
	displayResolution(t, p, "gemini-pro-latest", "", catalog.AmbiguousIdentity, "", "")
	for _, tc := range []struct{ raw, name, full string }{
		{"doubao-seed-2-0-pro-260215", "Seed 2.0 Pro", "bytedance-seed/seed-2.0-pro"},
		{"302ai/MiniMax-M2", "MiniMax-M2", "minimax/MiniMax-M2"},
	} {
		got := displayResolution(t, p, tc.raw, tc.name, catalog.ResolvedCatalog, "", "")
		if got.Source != "models.json" || got.CanonicalID != tc.full {
			t.Errorf("%q wrong provenance: %+v", tc.raw, got)
		}
	}
	old := []struct{ raw, name string }{
		{"gpt-5.3-codex-spark", "GPT-5.3 Codex Spark"}, {"claude-opus-4-8", "Claude Opus 4.8"}, {"claude-opus-5-5", "Claude Opus 5.5"},
		{"deepseek-v4.1-flash", "DeepSeek V4.1 Flash"}, {"deepseek-v4.1-flash-1017", "DeepSeek V4.1 Flash 1017"},
		{"deepseek-v4-flash", "DeepSeek V4 Flash"}, {"deepseek-v4-flash-0731", "DeepSeek V4 Flash 0731"},
		{"deepseek-v4-pro", "DeepSeek V4 Pro"}, {"doubao-seed-2-0-pro-260215", "Seed 2.0 Pro"}, {"glm-5.2", "GLM-5.2"}, {"glm-5.3", "GLM-5.3"},
	}
	var relay []portPublishedModel
	for i, tc := range old {
		relay = append(relay, portPublishedModel{fmt.Sprintf("relay-%02d", i), tc.raw, tc.raw, "", 1})
	}
	path := filepath.Join(testutil.RecycledTempDir(t), "modelsdev.json")
	displaySyncMD(t, path, portModelRawCatalog(relay...))
	p = Load(SourcePaths{ModelsDev: path}).Pricing
	for _, tc := range old {
		portCheckedModelDisplay(t, p, tc.raw, tc.name)
	}
}

// model_display_name_catalog.rs:237/1004/1088/1219.
func TestPortDisplayCatalogSourceDiagnosticsAndDiskRefresh(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	md, or := filepath.Join(dir, "modelsdev.json"), filepath.Join(dir, "openrouter.json")
	displaySyncMD(t, md, portModelRawCatalog(
		portPublishedModel{"alpha", "demo-conflict", "Alpha Name", "alpha/demo-conflict", 1},
		portPublishedModel{"beta", "demo-conflict", "Beta Name", "beta/demo-conflict", 1},
		portPublishedModel{"gamma", "demo-unnamed", "", "", 1},
		portPublishedModel{"vendor", "md-base", "MD Base", "", 1},
	))
	paths := SourcePaths{ModelsDev: md, OpenRouter: or}
	p := Load(paths).Pricing
	displayResolution(t, p, "demo-conflict", "", catalog.AmbiguousIdentity, "", "")
	displayResolution(t, p, "gamma/demo-unnamed", "", catalog.SourceUnavailable, catalog.CheckedNoMatch, catalog.UnavailableNotSynced)
	displayResolution(t, p, "missing-model-xyz", "", catalog.SourceUnavailable, catalog.CheckedNoMatch, catalog.UnavailableNotSynced)
	displaySyncOR(t, or, `{"data":[]}`)
	p = Load(paths).Pricing
	displayResolution(t, p, "gamma/demo-unnamed", "", catalog.NoTrustedName, catalog.CheckedNoMatch, catalog.CheckedNoMatch)
	displayResolution(t, p, "totally-unknown-model", "", catalog.NoIdentityEvidence, catalog.CheckedNoMatch, catalog.CheckedNoMatch)
	displayResolution(t, Load(SourcePaths{}).Pricing, "totally-unknown-model", "", catalog.SourceUnavailable, catalog.UnavailableNotSynced, catalog.UnavailableNotSynced)
	corrupt := filepath.Join(dir, "corrupt.json")
	portWritePriceFile(t, corrupt, "{not valid json")
	p = Load(SourcePaths{ModelsDev: md, OpenRouter: corrupt}).Pricing
	displayResolution(t, p, "missing-model-xyz", "", catalog.SourceUnavailable, catalog.CheckedNoMatch, catalog.UnavailableLoadFailed)
	denied := filepath.Join(dir, "deny-or.json")
	var loader Loader
	out := loader.loadCached(SourcePaths{ModelsDev: md, OpenRouter: denied}, "", func(path string) ([]byte, error) {
		if path == denied {
			return nil, &os.PathError{Op: "read", Path: path, Err: os.ErrPermission}
		}
		return os.ReadFile(path)
	})
	displayResolution(t, out.Pricing, "missing-model-xyz", "", catalog.SourceUnavailable, catalog.CheckedNoMatch, catalog.UnavailableLoadFailed)
	cached := `{"id":"vendor/or-cached-1","name":"Vendor: OR Cached One","pricing":{"prompt":"0.000001","completion":"0.000002"}}`
	displaySyncOR(t, or, `{"data":[`+cached+`,{"id":"vendor/or-unpriced-1","name":"Vendor: OR Unpriced One"}]}`)
	p = Load(SourcePaths{ModelsDev: filepath.Join(dir, "missing.json"), OpenRouter: or}).Pricing
	displayResolution(t, p, "or-cached-1", "Vendor: OR Cached One", catalog.ResolvedOpenRouter, catalog.UnavailableNotSynced, catalog.Matched)
	displayResolution(t, p, "missing-model-xyz", "", catalog.SourceUnavailable, catalog.UnavailableNotSynced, catalog.CheckedNoMatch)
	index := filepath.Join(dir, "pricing-index.json")
	var restarted Loader
	cold := loader.LoadCached(paths, index)
	if _, err := os.Stat(index); err != nil {
		t.Fatal(err)
	}
	warm := restarted.LoadCached(paths, index)
	if cold.CacheHit || !warm.CacheHit || warm.Signature != cold.Signature {
		t.Fatalf("did not prove cold-index recovery: %+v / %+v", cold, warm)
	}
	for _, p := range []*Pricing{cold.Pricing, warm.Pricing} {
		portCheckedModelDisplay(t, p, "md-base", "MD Base")
		portCheckedModelDisplay(t, p, "or-cached-1", "Vendor: OR Cached One")
		portCheckedModelDisplay(t, p, "or-unpriced-1", "Vendor: OR Unpriced One")
	}
	displaySyncOR(t, or, `{"data":[`+cached+`,{"id":"vendor/or-fresh-2","name":"Vendor: OR Fresh Two","pricing":{"prompt":"0.000003","completion":"0.000006"}}]}`)
	fresh := restarted.LoadCached(paths, index)
	if fresh.CacheHit || fresh.Signature == warm.Signature {
		t.Fatalf("changed snapshot bytes incorrectly hit index: %+v", fresh)
	}
	portCheckedModelDisplay(t, fresh.Pricing, "or-fresh-2", "Vendor: OR Fresh Two")
	portCheckedModelDisplay(t, fresh.Pricing, "or-unpriced-1", "")
}

// model_display_name_catalog.rs:383/738/786.
func TestPortDisplayCatalogOwnIdentityAndDualSourceMatrix(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	md, or := filepath.Join(dir, "modelsdev.json"), filepath.Join(dir, "openrouter.json")
	displaySyncMD(t, md, portModelRawCatalog(
		portPublishedModel{"deepseek", "deepseek-v4-flash", "Snapshot Channel Flash", "sample-lab/deepseek-v4-flash", 1},
		portPublishedModel{"sample-lab", "deepseek-v4-flash", "Sample Lab Flash", "", 3},
		portPublishedModel{"zhipuai", "glm-5.2", "GLM-5.2 0901", "zhipuai/glm-5.2-0901", 1},
		portPublishedModel{"zhipuai", "glm-5.2-0901", "GLM-5.2 0901", "", 1},
		portPublishedModel{"relay", "demo-pro-9", "Relay Demo Pro", "publisher/demo-pro-9", 1},
		portPublishedModel{"publisher", "demo-pro-9", "Demo Pro Nine", "", 1},
		portPublishedModel{"publisher", "md-only-1", "MD Only One", "", 1},
		portPublishedModel{"publisher", "both-same-1", "Both Same Canonical", "", 1},
		portPublishedModel{"publisher", "priced-no-name", "", "", 2},
		portPublishedModel{"zhipuai", "glm-alias-demo", "", "", 1},
		portPublishedModel{"openrouter", "z-ai/glm-alias-demo", "", "zhipuai/glm-alias-demo", 1},
		portPublishedModel{"author-a", "split-target", "Author A Split", "", 1},
	))
	displaySyncOR(t, or, `{"data":[
		{"id":"publisher/both-same-1","name":"Publisher: Both Same OR","pricing":{"prompt":"0.000001","completion":"0.000002"}},
		{"id":"publisher/or-only-1","name":"Publisher: OR Only One","pricing":{"prompt":"0.000001","completion":"0.000002"}},
		{"id":"publisher/priced-no-name","name":"Publisher: OR Supplemented","pricing":{"prompt":"0.000002","completion":"0.000004"}},
		{"id":"z-ai/glm-alias-demo","name":"Z.ai: GLM Alias Demo","pricing":{"prompt":"0.000001","completion":"0.000002"}},
		{"id":"author-b/split-target","name":"Author B Split","pricing":{"prompt":"0.000001","completion":"0.000002"}},
		{"id":"publisher/or-only-1:free","name":"Publisher: OR Only One (free)","pricing":{"prompt":"0","completion":"0"}}]}`)
	mdRev, orRev := filepath.Join(dir, "md-reverse.json"), filepath.Join(dir, "or-reverse.json")
	displayReverse(t, md, mdRev)
	displayReverse(t, or, orRev)
	for _, paths := range []SourcePaths{{ModelsDev: md, OpenRouter: or}, {ModelsDev: mdRev, OpenRouter: orRev}} {
		p := Load(paths).Pricing
		if got := p.StatsModelKey("deepseek/deepseek-v4-flash"); got != "deepseek/deepseekv4flash" ||
			p.StatsModelKey("sample-lab/deepseek-v4-flash") != "samplelab/deepseekv4flash" {
			t.Errorf("snapshot redirected a publisher or merged an independent model: %q", got)
		}
		for _, tc := range []struct{ raw, name string }{{"deepseek/deepseek-v4-flash", "DeepSeek V4 Flash"}, {"zhipuai/glm-5.2", "GLM-5.2"}} {
			if got := displayResolution(t, p, tc.raw, tc.name, catalog.ResolvedCatalog, "", ""); got.CanonicalID != tc.raw {
				t.Errorf("stats or snapshot mapped official own identity: %+v", got)
			}
		}
		portCheckedModelDisplay(t, p, "sample-lab/deepseek-v4-flash", "Sample Lab Flash")
		portCheckedModelDisplay(t, p, "relay/demo-pro-9", "Demo Pro Nine")
		displayResolution(t, p, "md-only-1", "MD Only One", catalog.ResolvedSnapshot, catalog.Matched, catalog.CheckedNoMatch)
		for _, raw := range []string{"or-only-1", "publisher/or-only-1", "openrouter/publisher/or-only-1"} {
			displayResolution(t, p, raw, "Publisher: OR Only One", catalog.ResolvedOpenRouter, catalog.CheckedNoMatch, catalog.Matched)
		}
		displayResolution(t, p, "both-same-1", "Both Same Canonical", catalog.ResolvedSnapshot, catalog.Matched, catalog.Matched)
		for _, raw := range []string{"priced-no-name", "publisher/priced-no-name"} {
			displayResolution(t, p, raw, "Publisher: OR Supplemented", catalog.ResolvedOpenRouter, "", "")
		}
		for _, raw := range []string{"glm-alias-demo", "zhipuai/glm-alias-demo", "z-ai/glm-alias-demo"} {
			displayResolution(t, p, raw, "Z.ai: GLM Alias Demo", catalog.ResolvedOpenRouter, "", "")
		}
		displayResolution(t, p, "split-target", "", catalog.ConflictingSources, catalog.AmbiguousOrConflict, catalog.AmbiguousOrConflict)
		portCheckedModelDisplay(t, p, "author-a/split-target", "Author A Split")
		portCheckedModelDisplay(t, p, "author-b/split-target", "Author B Split")
		portCheckedModelDisplay(t, p, "or-only-1:free", "Publisher: OR Only One (free)")
		for _, raw := range []string{"other-channel/or-only-1", "publisher/or-only-1-preview", "publisher/or-only-1-20261126", "or-only-1-preview", "or-only-1-20261126", "publisher/md-only-1:free"} {
			portCheckedModelDisplay(t, p, raw, "")
		}
		displayResolution(t, p, "unmatched-bare-id-999", "", catalog.NoIdentityEvidence, catalog.CheckedNoMatch, catalog.CheckedNoMatch)
		displayResolution(t, p, "unknown-ns/unmatched-model-999", "", catalog.NoTrustedName, catalog.CheckedNoMatch, catalog.CheckedNoMatch)
	}
}
