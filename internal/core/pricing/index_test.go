package pricing

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPricingDigestMatchesRustByteSliceHash(t *testing.T) {
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	for _, tt := range []struct {
		body []byte
		want string
	}{
		{nil, "bd60acb658c79e45"}, {[]byte("abc"), "4aa3e4b34416e6c9"},
		{[]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, "2e32dd0f6ebba1f7"},
		{[]byte("中😀"), "b50c418767d1e9c7"}, {all, "f5e9ac4e64176c6d"},
	} {
		if got := pricingDigest(tt.body); got != tt.want {
			t.Errorf("length %d digest = %s, want %s", len(tt.body), got, tt.want)
		}
	}
}

func TestPricingIndexCurrentExactAndVersion12Rebuilt(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	path := filepath.Join(dir, "pricing-index.json")
	external := filepath.Join(dir, "pricing.toml")
	price := []byte("[[model]]\nprefix = 'synthetic/Alpha-1'\ninput = 0.1234567890123456789\n")
	if err := os.WriteFile(external, price, 0600); err != nil {
		t.Fatal(err)
	}
	sources := SourcePaths{External: external}
	sig := fmt.Sprintf("rules:%d|%s:sha:%s|-:none|-:none", IndexVersion, external, pricingDigest(price))
	legacy := fmt.Sprintf(`{"v":12,"sig":%q,"synced_at":"frozen","warnings":["old warning"],"entries":[{"prefix":"alpha1","display":"synthetic/Alpha-1","name":null,"tier":0,"input":"9","output":null,"cache_write":null,"cache_read":null}]}`, sig)
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	var l Loader
	rebuilt := l.LoadCached(sources, path)
	if rebuilt.CacheHit || !rebuilt.Cacheable || rebuilt.Signature != sig || len(rebuilt.Warnings()) != 0 {
		t.Fatalf("rebuild status: %+v", rebuilt)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(raw, []byte(`"0.1234567890123456789"`)) || !bytes.Contains(raw, []byte(fmt.Sprintf(`"v": %d`, IndexVersion))) {
		t.Fatalf("rebuilt index: %s (%v)", raw, err)
	}
	var other Loader
	fromDisk := other.LoadCached(sources, path)
	if !fromDisk.CacheHit || fromDisk.Pricing.byPrefix["alpha1"][0].Plan.Base.Input.Value.String() != "0.1234567890123456789" {
		t.Fatalf("could not restore current index exactly: %+v", fromDisk)
	}
	if got := other.LoadCached(sources, path); !got.CacheHit || got.Pricing != fromDisk.Pricing {
		t.Fatal("did not reuse healthy unchanged memory index")
	}
	policy := "0.1234567890123456790"
	if err := os.WriteFile(external, []byte(strings.ReplaceAll(string(price), "0.1234567890123456789", policy)), 0600); err != nil {
		t.Fatal(err)
	}
	changed := other.LoadCached(sources, path)
	if changed.CacheHit || changed.Signature == sig || changed.Pricing.byPrefix["alpha1"][0].Plan.Base.Input.Value.String() != "0.123456789012345679" {
		t.Fatalf("same-length change not reflected in signature: %+v", changed)
	}
}

func TestPricingTemporaryReadFailureNeverOverwritesHealthyIndex(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	external, path := filepath.Join(dir, "pricing.toml"), filepath.Join(dir, "pricing-index.json")
	if err := os.WriteFile(external, []byte("[[model]]\nprefix = 'safe'\ninput = 3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var loader Loader
	sources := SourcePaths{External: external}
	first := loader.LoadCached(sources, path)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	failure := loader.loadCached(sources, path, func(string) ([]byte, error) { return nil, fs.ErrPermission })
	if failure.CacheHit || failure.Cacheable || failure.Pricing == first.Pricing || len(failure.ReadFailureWarnings()) != 1 {
		t.Fatalf("unexpected read failure status: %+v", failure)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("healthy index overwritten after transient failure: %v", err)
	}
	restored := loader.LoadCached(sources, path)
	if !restored.CacheHit || restored.Pricing != first.Pricing || restored.Signature != first.Signature {
		t.Fatal("previous healthy cache was replaced during transient failure")
	}
}

func TestPricingIntegratedThreeSourcesPreserveExactWinnersAndPolicies(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	paths := SourcePaths{External: filepath.Join(dir, "pricing.toml"), ModelsDev: filepath.Join(dir, "md.json"), OpenRouter: filepath.Join(dir, "or.json")}
	files := map[string]string{
		paths.External: `[[model]]
prefix = 'external/edge'
input = 0.1234567890123456789
[[model_policy]]
prefix = 'edge'
channel = 'ext'
source = 'models.dev'
cache_read = 'same_as_input'
[[model_policy]]
prefix = 'edge'
channel = 'fixed'
source = 'models.dev'
cache_read = 'same_as_input'
`,
		paths.ModelsDev:  `{"v":4,"synced_at":"demo","entries":[{"id":"ext/edge","name":"Edge","input":0.1234567890123456790},{"id":"fixed/edge","input":"0.05","cache_read":"0"}]}`,
		paths.OpenRouter: `{"v":2,"synced_at":"demo","entries":[{"id":"router/edge","prompt":"0.00000012345678901234567891"},{"id":"router/conversion","prompt":"0.00000014"}]}`,
	}
	for path, body := range files {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	o := Load(paths)
	if o.RawModelsDevCount != 2 || o.RawOpenRouterCount != 2 || len(o.Warnings()) != 0 {
		t.Fatalf("load status: %+v", o)
	}
	for _, tt := range []struct{ raw, amount string }{{"edge", "0.123456789012345679"}, {"conversion", "0.14"}} {
		got := o.Pricing.Estimate(tt.raw, model.TokenCounts{Input: 1_000_000}, time.Time{})
		if got == nil || !got.Complete || got.Cost.String() != tt.amount {
			t.Errorf("estimate %s = %+v, want %s", tt.raw, got, tt.amount)
		}
	}
	for _, entry := range o.Pricing.byPrefix["edge"] {
		switch entry.Display {
		case "ext/edge":
			if entry.Plan.Base.CacheRead.Kind != RateSameAsInput {
				t.Error("model policy did not fill absent rate")
			}
		case "fixed/edge":
			if entry.Plan.Base.CacheRead.Kind != RateFixed || !entry.Plan.Base.CacheRead.Value.IsZero() {
				t.Error("model policy replaced explicit zero")
			}
		}
	}
}

func TestPricingIndexRejectsMalformedCurrentPlanRatherThanRestoringUnknownRates(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	index := filepath.Join(dir, "pricing-index.json")
	for _, plan := range []string{
		`{}`,
		`{"base":null}`,
		`{"base":{},"basis":"unsupported"}`,
		`{"base":{},"application":"marginal"}`,
		`{"base":{},"segments":null}`,
		`{"base":{},"segments":[{"prices":{}}]}`,
		`{"base":{},"schedules":[{"prices":{},"periods":[{"start_time":"01:00","prices":{}}]}]}`,
		`{"base":{"cache_write_tiers":{"five_min":null}}}`,
	} {
		body := fmt.Sprintf(`{"v":%d,"sig":"frozen","synced_at":"frozen","entries":[{"prefix":"sample","display":"sample","tier":0,"plan":%s}]}`, IndexVersion, plan)
		if err := os.WriteFile(index, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if fetched, err := LoadIndex(index); err == nil || fetched != nil {
			t.Errorf("malformed current plan accepted: %s", plan)
		}
	}
}
