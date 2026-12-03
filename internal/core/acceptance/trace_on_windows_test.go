//go:build acceptance && windows

package acceptance

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestAcceptanceTraceAppendEvidenceAndLoopbackOnly(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	cfg, err := ValidateAcceptanceEnv(root, "", BeforeSpawn)
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"https://127.0.0.1:18800", "http://localhost:18800", "http://127.0.0.1:0", "http://127.0.0.1:18800/?q=1"} {
		if _, err := newTrace(cfg, &base, nil); err == nil {
			t.Errorf("accepted disallowed pricing base %q", base)
		}
	}
	if _, err := newTrace(Config{Root: cfg.Root}, nil, nil); err == nil {
		t.Fatal("validated trace accepted forged Config")
	}
	tracePath := filepath.Join(root, "acceptance-trace.jsonl")
	base := "http://127.0.0.1:18800/"
	first, err := newTrace(cfg, &base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := first.pricingURL("/openrouter/api/v1/models"); err != nil || got != base+"openrouter/api/v1/models" {
		t.Fatalf("pricing = %q, %v", got, err)
	}
	if _, err := first.pricingURL("/other"); err == nil {
		t.Fatal("unrecognized acceptance pricing endpoint")
	}
	if _, err := os.Lstat(tracePath); !os.IsNotExist(err) {
		t.Fatalf("bootstrap created a trace before the first event: %v", err)
	}
	if err := first.record("business_ready", map[string]any{"seq": 999}); err != nil {
		t.Fatal(err)
	}
	second, err := newTrace(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.pricingURL("/modelsdev/api.json"); err == nil {
		t.Fatal("acceptance pricing fell back without a loopback config")
	}
	settings := filepath.Join(root, "settings.toml")
	if err := os.WriteFile(settings, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := second.consentSaved(settings); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	type evidence struct {
		Seq   int    `json:"seq"`
		MS    int    `json:"monotonic_ms"`
		Event string `json:"event"`
		Path  string `json:"path"`
		Hex   string `json:"settings_bytes_hex"`
		Hash  struct {
			Algorithm string
			Value     string
		} `json:"settings_hash"`
	}
	var records []evidence
	for sc.Scan() {
		records = append(records, evidence{})
		if err := json.Unmarshal(sc.Bytes(), &records[len(records)-1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0].Seq != 1 || records[1].Seq != 2 ||
		records[0].MS >= records[1].MS || records[1].Event != "consent_saved" ||
		records[1].Path != settings || records[1].Hex != "68656c6c6f" ||
		records[1].Hash.Algorithm != "fnv1a64" || records[1].Hash.Value != "a430d84680aabd0b" {
		t.Fatalf("invalid restart/consent evidence: %+v", records)
	}
}

func TestAcceptanceTraceRejectsHardLinkBeforeBootstrapAndFirstAppend(t *testing.T) {
	for _, beforeBoot := range []bool{true, false} {
		t.Run(map[bool]string{true: "bootstrap", false: "append"}[beforeBoot], func(t *testing.T) {
			fixture := testutil.RecycledTempDir(t)
			root := filepath.Join(fixture, "root")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			cfg, err := ValidateAcceptanceEnv(root, "", BeforeSpawn)
			if err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(fixture, "outside.jsonl")
			if err := os.WriteFile(outside, nil, 0600); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, "acceptance-trace.jsonl")
			if beforeBoot {
				if err := os.Link(outside, target); err != nil {
					t.Fatal(err)
				}
			}
			trace, err := newTrace(cfg, nil, nil)
			if beforeBoot {
				if err == nil {
					t.Fatal("bootstrap accepted trace hard link")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Link(outside, target); err != nil {
					t.Fatal(err)
				}
				if err := trace.record("business_ready", nil); err == nil {
					t.Fatal("record accepted trace hard link created after bootstrap")
				}
			}
			if got, err := os.ReadFile(outside); err != nil || len(got) != 0 {
				t.Fatalf("outside witness changed: %q, %v", got, err)
			}
		})
	}
}
