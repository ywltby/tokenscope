package integration_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type goldenEvidenceManifest struct {
	Version      int                           `json:"version"`
	RustBaseline string                        `json:"rust_baseline"`
	FrozenClock  string                        `json:"frozen_clock"`
	DefaultTZ    string                        `json:"default_timezone"`
	InputMTime   string                        `json:"input_mtime"`
	Oracle       map[string]string             `json:"oracle_sha256"`
	Cases        map[string]goldenEvidenceCase `json:"cases"`
}

type goldenEvidenceCase struct {
	Input     map[string]string `json:"input_sha256"`
	Artifact  string            `json:"rust_output_sha256"`
	Approvals string            `json:"approvals_sha256,omitempty"`
}

func hashEvidenceFile(t *testing.T, path string) string {
	t.Helper()
	return fmt.Sprintf("%x", sha256.Sum256(goldenRead(t, path)))
}

func evidenceTree(t *testing.T, root string) map[string]string {
	t.Helper()
	actual := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unexpected non-file evidence input: %s", p)
		}
		name, err := filepath.Rel(root, p)
		if err == nil {
			actual[filepath.ToSlash(name)] = hashEvidenceFile(t, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return actual
}

func TestGoldenEvidenceMetadata(t *testing.T) {
	root := filepath.Join(goldenRepo(t), "testdata", "golden")
	var evidence goldenEvidenceManifest
	raw := goldenRead(t, filepath.Join(root, "manifest.json"))
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(&evidence); err != nil {
		t.Fatal(err)
	}
	if evidence.Version != 1 || evidence.RustBaseline != pinnedRustCommit ||
		evidence.FrozenClock != coreNow || evidence.DefaultTZ != coreZone || evidence.InputMTime != inputMTime.Format(time.RFC3339) {
		t.Fatalf("wrong golden fixture provenance: %+v", evidence)
	}
	for _, path := range []string{"oracle/clock.patch", "oracle/export_golden_oracle.rs", "known_fixes.json"} {
		if got := hashEvidenceFile(t, filepath.Join(root, filepath.FromSlash(path))); got != evidence.Oracle[path] {
			t.Errorf("runtime evidence SHA for %s got %s want %s", path, got, evidence.Oracle[path])
		}
	}
	if len(evidence.Oracle) != 3 {
		t.Errorf("unexpected oracle provenance list: %v", evidence.Oracle)
	}
	base := filepath.Join(root, "cases")
	cases := allGoldenCases(t, base)
	if len(cases) != len(evidence.Cases) {
		t.Fatalf("manifest has %d cases; found %d fixture directories", len(evidence.Cases), len(cases))
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			c, ok := evidence.Cases[name]
			if !ok {
				t.Fatal("missing case provenance")
			}
			dir := filepath.Join(base, filepath.FromSlash(name))
			got := evidenceTree(t, filepath.Join(dir, "input"))
			if !sameHashes(got, c.Input) {
				t.Errorf("fixture file SHA differs: got %v want %v", got, c.Input)
			}
			if got := hashEvidenceFile(t, filepath.Join(dir, "rust.json")); got != c.Artifact {
				t.Errorf("Rust evidence SHA got %s want %s", got, c.Artifact)
			}
			approvalPath := filepath.Join(dir, "approvals.json")
			if _, err := os.Stat(approvalPath); err == nil {
				if got := hashEvidenceFile(t, approvalPath); got != c.Approvals {
					t.Errorf("approval SHA got %s want %s", got, c.Approvals)
				}
			} else if !os.IsNotExist(err) || c.Approvals != "" {
				t.Fatalf("approval registry expected but unavailable: SHA %q %v", c.Approvals, err)
			}
		})
	}
}

func TestGoldenApprovalRegistryIsExactAndAccountsForEveryException(t *testing.T) {
	type fix struct {
		ID         string   `json:"id"`
		Mode       string   `json:"mode"`
		Fixture    string   `json:"fixture"`
		ExactPairs int      `json:"exact_pairs"`
		Package    string   `json:"package"`
		Tests      []string `json:"tests"`
		Notes      string   `json:"notes"`
	}
	root := filepath.Join(goldenRepo(t), "testdata", "golden")
	var fixes []fix
	p := filepath.Join(root, "known_fixes.json")
	d := json.NewDecoder(strings.NewReader(string(goldenRead(t, p))))
	d.DisallowUnknownFields()
	if err := d.Decode(&fixes); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(root, "cases")
	seenID := map[string]bool{}
	pairs := map[string]int{}
	for _, f := range fixes {
		if f.ID == "" || f.Notes == "" || seenID[f.ID] {
			t.Fatalf("missing description or duplicate known fix: %+v", f)
		}
		seenID[f.ID] = true
		switch f.Mode {
		case "exact_pairs":
			if !fs.ValidPath(f.Fixture) || f.Fixture == "." || f.ExactPairs < 1 || pairs[f.Fixture] != 0 ||
				f.Package != "" || len(f.Tests) != 0 {
				t.Fatalf("not an exact fixture-scoped exception: %+v", f)
			}
			pairs[f.Fixture] = f.ExactPairs
		case "go_regression":
			if f.Fixture != "" || f.ExactPairs != 0 || !fs.ValidPath(f.Package) || !strings.HasPrefix(f.Package, "internal/core/") || len(f.Tests) == 0 {
				t.Fatalf("Go-only evidence must name tests and cannot grant a golden exception: %+v", f)
			}
		default:
			t.Fatalf("unrecognized known fix approval mode %q", f.Mode)
		}
	}
	for _, name := range allGoldenCases(t, base) {
		if count := len(loadGoldenApprovals(t, filepath.Join(base, filepath.FromSlash(name)), name)); count != pairs[name] {
			t.Errorf("%s has %d exact pairs outside the declared registry count %d", name, count, pairs[name])
		}
		delete(pairs, name)
	}
	if len(pairs) != 0 {
		t.Errorf("approved pairs not attached to runnable fixtures: %v", pairs)
	}
}
