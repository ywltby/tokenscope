package pricing

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/testutil"
)

const (
	restartStageEnv = "TOKENSCOPE_PORT_PRICING_RESTART_STAGE"
	restartRootEnv  = "TOKENSCOPE_PORT_PRICING_RESTART_ROOT"
	restartModeEnv  = "TOKENSCOPE_PORT_PRICING_RESTART_MODE"
	restartExternal = "[[model]]\nprefix='m'\ninput=2.0\noutput=1.0\n[[model]]\nprefix='m0'\ninput=2.0\noutput=1.0\ncache_write=0.0\n"
	restartRouter   = `{"v":2,"synced_at":"2026-10-17T08:00:00Z","entries":[{"id":"model","name":null,"prompt":0.000002,"completion":0.000003,"cache_read":0.0000005,"cache_write":0.0}]}`
)

// pricing_index_restart.rs, all five process-cold cases. An actual new
// process has no in-memory cache; each mutation starts from a valid signed index.
func TestPortPricingRestartRestoresExactSource(t *testing.T) {
	if stage, ok := os.LookupEnv(restartStageEnv); ok {
		portPricingRestartChild(t, stage)
		return
	}
	for _, mode := range []string{"stale_v6", "degraded_v7", "v10", "negative_plan", "negative_flat"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			_, router := restartPaths(root, mode)
			if router {
				portWritePriceFile(t, filepath.Join(root, "pricing-openrouter.json"), restartRouter)
			} else {
				portWritePriceFile(t, filepath.Join(root, "pricing.toml"), restartExternal)
			}
			run := func(stage string) {
				t.Helper()
				binary, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				cmd := exec.CommandContext(ctx, binary, "-test.run=^TestPortPricingRestartRestoresExactSource$", "-test.count=1")
				cmd.Env = append(os.Environ(), restartStageEnv+"="+stage, restartRootEnv+"="+root, restartModeEnv+"="+mode)
				if b, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("fresh process %s/%s: %v\n%s", mode, stage, err, b)
				}
			}
			run("seed")
			path := filepath.Join(root, "pricing-index.json")
			index, err := LoadIndex(path)
			if err != nil || index == nil || index.V != IndexVersion {
				t.Fatalf("seed index %v: %v", index, err)
			}
			switch mode {
			case "stale_v6":
				index.V = 6
				for i := range index.Entries {
					index.Entries[i].Plan.Base.CacheRead = RateSpec{}
					index.Entries[i].CacheRead = nil
				}
			case "degraded_v7":
				index.V = 7
				index.Warnings = []string{"stale degraded data"}
				for i := range index.Entries {
					index.Entries[i].Plan.Base.Input = coreRate(t, "99")
				}
			case "v10":
				index.V = 10
				index.Sig = "v10-signature-from-previous-version"
			case "negative_plan":
				for i := range index.Entries {
					index.Entries[i].Plan.Base.Input = coreRate(t, "-5")
				}
			case "negative_flat":
				for i := range index.Entries {
					e := &index.Entries[i]
					if e.Prefix == "m" {
						e.Plan = nil
						neg := coreRate(t, "-5").Value
						e.Input = &neg
					}
				}
			default:
				t.Fatal(mode)
			}
			if err = SaveIndex(path, *index); err != nil {
				t.Fatal(err)
			}
			run("cold_rebuild")
			run("current_hit")
			if mode == "negative_flat" {
				index, err = LoadIndex(path)
				if err != nil || index == nil {
					t.Fatalf("rebuilt index %v: %v", index, err)
				}
				for i := range index.Entries {
					e := &index.Entries[i]
					if e.Prefix == "m0" {
						e.Plan = nil
					}
				}
				if err = SaveIndex(path, *index); err != nil {
					t.Fatal(err)
				}
				run("flat_zero_hit")
			}
		})
	}
}

func restartPaths(root, mode string) (SourcePaths, bool) {
	switch mode {
	case "stale_v6", "v10":
		return SourcePaths{OpenRouter: filepath.Join(root, "pricing-openrouter.json")}, true
	case "degraded_v7", "negative_plan", "negative_flat":
		return SourcePaths{External: filepath.Join(root, "pricing.toml")}, false
	default:
		panic(fmt.Sprintf("unknown pricing restart fixture: %q", mode))
	}
}

func portPricingRestartChild(t *testing.T, stage string) {
	root, mode := os.Getenv(restartRootEnv), os.Getenv(restartModeEnv)
	if !filepath.IsAbs(root) || !strings.HasPrefix(filepath.Base(root), "ts-go-") {
		t.Fatalf("ineligible synthetic restart root %q", root)
	}
	paths, router := restartPaths(root, mode)
	index := filepath.Join(root, "pricing-index.json")
	var loader Loader
	out := loader.LoadCached(paths, index)
	switch stage {
	case "seed", "cold_rebuild":
		if out.CacheHit {
			t.Fatalf("%s unexpectedly trusted existing derived index %+v", stage, out)
		}
	case "current_hit", "flat_zero_hit":
		if !out.CacheHit {
			t.Fatalf("%s did not restore valid current index %+v", stage, out)
		}
	default:
		t.Fatal(stage)
	}
	if (stage == "seed" || mode == "stale_v6" || mode == "degraded_v7" || mode == "v10") && len(out.Warnings()) != 0 {
		t.Fatalf("stale warnings or source errors after %s: %v", stage, out.Warnings())
	}
	find := func(k string) PriceRates {
		t.Helper()
		all := out.Pricing.byPrefix[k]
		if len(all) != 1 {
			t.Fatalf("missing unique rebuilt %s: %v", k, all)
		}
		return all[0].Plan.Base
	}
	if router {
		p := find("model")
		if p.CacheRead.Kind != RateFixed || p.CacheRead.Value.String() != "0.5" ||
			p.CacheWrite.Kind != RateFixed || p.CacheWrite.Value.String() != "0" {
			t.Fatalf("OpenRouter cache rates changed after restart: %+v", p)
		}
	} else {
		p, z := find("m"), find("m0")
		if p.Input.Kind != RateFixed || p.Input.Value.String() != "2" ||
			z.CacheWrite.Kind != RateFixed || z.CacheWrite.Value.String() != "0" {
			t.Fatalf("expected valid source input and explicit zero: m=%+v m0=%+v", p, z)
		}
	}
	raw, err := LoadIndex(index)
	if err != nil || raw == nil || raw.V != IndexVersion {
		t.Fatalf("restored index %v: %v", raw, err)
	}
}
