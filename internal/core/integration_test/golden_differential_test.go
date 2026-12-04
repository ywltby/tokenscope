package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/golden"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const pinnedRustCommit = "566b2664c9d74dfe6bc06589093fb8c46b76c0e5"
const coreNow = "2026-11-01T08:30:00Z"
const coreZone = "UTC"

var inputMTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func goldenRepo(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(path, "go.mod")); err != nil {
		t.Fatal(err)
	}
	return path
}

func cloneGoldenInputs(t *testing.T, source, dest string) map[string]string {
	t.Helper()
	h := map[string]string{}
	err := filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dest, rel)
		if d.IsDir() {
			return os.Mkdir(out, 0700)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("golden fixture must use ordinary input files: %s", path)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err = os.WriteFile(out, b, 0600); err != nil {
			return err
		}
		if err = os.Chtimes(out, inputMTime, inputMTime); err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		h[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func goldenRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func runGoldenEngine(t *testing.T, workspace, exe, at, tz string) []byte {
	t.Helper()
	out := filepath.Join(workspace, "oracle-output.json")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--workspace", workspace, "--now", at, "--tz", tz, "--out", out)
	cmd.Dir = workspace
	if log, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s export failed: %v\n%s", exe, err, log)
	}
	return goldenRead(t, out)
}

func buildGoOracle(t *testing.T, repo, scratch string) string {
	t.Helper()
	target := filepath.Join(scratch, "diff-harness.exe")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", target, "./cmd/diff-harness")
	cmd.Dir = repo
	if log, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build Go golden exporter: %v\n%s", err, log)
	}
	return target
}

func unchangedGoldenInput(t *testing.T, root string, expected map[string]string) {
	t.Helper()
	for rel, sum := range expected {
		f := filepath.Join(root, filepath.FromSlash(rel))
		if got := fmt.Sprintf("%x", sha256.Sum256(goldenRead(t, f))); got != sum {
			t.Errorf("golden input changed %s: got %s, want %s", rel, got, sum)
		}
		if stat, err := os.Stat(f); err != nil || !stat.ModTime().Equal(inputMTime) {
			t.Errorf("golden input mtime changed %s: %v %v", rel, stat, err)
		}
	}
}

const captureFlag = "TOKENSCOPE_GOLDEN_CAPTURE"

func allGoldenCases(t *testing.T, base string) []string {
	t.Helper()
	var cases []string
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() || d.Name() != "input" {
			return nil
		}
		if _, err := os.Stat(filepath.Join(p, "oracle-input.json")); err != nil {
			return err
		}
		name, err := filepath.Rel(base, filepath.Dir(p))
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if !fs.ValidPath(name) || name == "." {
			return fmt.Errorf("bad fixture name: %q", name)
		}
		cases = append(cases, name)
		return filepath.SkipDir
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no evidence fixtures present")
	}
	return cases
}

// An old history DB is a materialized work product, not a writable source.
// Keep the original seed bytes hashed and invariant alongside each clone.
func prepareGoldenInputs(t *testing.T, workspace string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(workspace, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(workspace, "seed", "history.db")
	if _, err := os.Lstat(seed); os.IsNotExist(err) {
		return
	}
	from := goldenRead(t, seed)
	file, err := os.OpenFile(filepath.Join(workspace, "data", "history.db"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write(from); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
}

func loadGoldenApprovals(t *testing.T, dir, name string) []golden.ApprovedDifference {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "approvals.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var a []golden.ApprovedDifference
	if err = json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	for _, d := range a {
		if d.Fixture != name {
			t.Fatalf("approval for %q in %q", d.Fixture, name)
		}
	}
	return a
}

func saveGoldenCapture(t *testing.T, repo, name string, b []byte) {
	t.Helper()
	phaseEvidence := filepath.Join(repo, "target", "go-phase4-evidence")
	dir := filepath.Join(phaseEvidence, "golden-capture")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || !strings.EqualFold(dir, resolved) {
		t.Fatal("golden capture dir is redirected", err)
	}
	filePath := filepath.Join(dir, strings.ReplaceAll(name, "/", "__")+".rust.json")
	b = append(b, '\n')
	f, err := os.OpenFile(filePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if os.IsExist(err) {
		if string(goldenRead(t, filePath)) != string(b) {
			t.Fatalf("existing capture %s differs; no overwrite", filePath)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(b); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	t.Log("captured approved Rust evidence:", filePath)
}

func TestGoldenDifferential(t *testing.T) {
	rust := os.Getenv("TOKENSCOPE_GOLDEN_RUST")
	if rust == "" {
		t.Skip("set TOKENSCOPE_GOLDEN_RUST to the isolated pinned oracle for the live gate")
	}
	if !filepath.IsAbs(rust) {
		t.Fatal("live Rust oracle must be an absolute path")
	}
	repo := goldenRepo(t)
	base := filepath.Join(repo, "testdata", "golden", "cases")
	binary := buildGoOracle(t, repo, testutil.RecycledTempDir(t))
	for _, name := range allGoldenCases(t, base) {
		t.Run(name, func(t *testing.T) {
			caseDir := filepath.Join(base, filepath.FromSlash(name))
			root := testutil.RecycledTempDir(t)
			x, y, z := filepath.Join(root, "rust-a"), filepath.Join(root, "rust-b-alternate"), filepath.Join(root, "go")
			from := filepath.Join(caseDir, "input")
			hx, hy, hz := cloneGoldenInputs(t, from, x), cloneGoldenInputs(t, from, y), cloneGoldenInputs(t, from, z)
			if !sameHashes(hx, hy) || !sameHashes(hx, hz) {
				t.Fatal("input copies are not identical")
			}
			prepareGoldenInputs(t, x)
			prepareGoldenInputs(t, y)
			for _, rustWorkspace := range []string{x, y} {
				if _, err := golden.MaterializeFixtureJunctions(t.Context(), rustWorkspace); err != nil {
					t.Fatal(err)
				}
			}
			a := runGoldenEngine(t, x, rust, coreNow, coreZone)
			b := runGoldenEngine(t, y, rust, coreNow, coreZone)
			if err := golden.Compare(a, b, golden.Options{Fixture: name, RustRoot: x, GoRoot: y}); err != nil {
				t.Fatalf("Rust vs Rust: %v", err)
			}
			t.Logf("Rust %s independent A/B zero differences", pinnedRustCommit)
			prepareGoldenInputs(t, z)
			c := runGoldenEngine(t, z, binary, coreNow, coreZone)
			for _, p := range []string{x, y, z} {
				unchangedGoldenInput(t, p, hx)
			}
			approvals := loadGoldenApprovals(t, caseDir, name)
			if err := golden.Compare(a, c, golden.Options{Fixture: name, RustRoot: x, GoRoot: z, Approved: approvals}); err != nil {
				t.Fatalf("Rust vs Go: %v", err)
			}
			t.Logf("Rust vs Go zero unapproved differences, %d exact approved pairs", len(approvals))
			if os.Getenv(captureFlag) == "1" {
				out, err := golden.Normalize(a, x)
				if err != nil {
					t.Fatal(err)
				}
				saveGoldenCapture(t, repo, name, out)
			}
		})
	}
}

func sameHashes(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestGoldenReplay(t *testing.T) {
	repo := goldenRepo(t)
	base := filepath.Join(repo, "testdata", "golden", "cases")
	at, err := time.Parse(time.RFC3339, coreNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range allGoldenCases(t, base) {
		t.Run(name, func(t *testing.T) {
			input := filepath.Join(base, filepath.FromSlash(name))
			expected := goldenRead(t, filepath.Join(input, "rust.json"))
			ws := filepath.Join(testutil.RecycledTempDir(t), "任意位置-replay")
			h := cloneGoldenInputs(t, filepath.Join(input, "input"), ws)
			prepareGoldenInputs(t, ws)
			result, err := golden.ExportWorkspace(context.Background(), ws, at, coreZone)
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			unchangedGoldenInput(t, ws, h)
			approvals := loadGoldenApprovals(t, input, name)
			if err := golden.Compare(expected, got, golden.Options{Fixture: name, GoRoot: ws, Approved: approvals}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
