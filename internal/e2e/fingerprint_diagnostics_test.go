package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestRealDataDiagnosticIsMinimalAndScopedToOneRun(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	const body = "sensitive-synthetic-body"
	write := func(dir, name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"private-old", "private-content", "private-meta"} {
		write(root, name, body)
	}
	modTime := time.Unix(1_700_000_000, 0)
	setTime := func(path string, mtime time.Time) {
		t.Helper()
		if err := os.Chtimes(path, modTime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	setTime(filepath.Join(root, "private-meta"), modTime)
	setTime(filepath.Join(root, "private-content"), modTime)
	setTime(root, modTime)
	a, err := newRealDataGuard(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	b, err := newRealDataGuard(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if _, diff, err := a.check(t.Context(), "suite-final"); err != nil || diff != nil {
		t.Fatalf("unchanged tree emitted diagnostics: %+v, %v", diff, err)
	}
	// A second synthetic tree represents the later view without deleting
	// or moving any fixture.
	afterRoot := testutil.RecycledTempDir(t)
	write(afterRoot, "private-new", body)
	write(afterRoot, "private-content", strings.ToUpper(body))
	write(afterRoot, "private-meta", body)
	setTime(filepath.Join(afterRoot, "private-meta"), modTime.Add(time.Hour))
	setTime(filepath.Join(afterRoot, "private-content"), modTime)
	setTime(afterRoot, modTime)
	a.root, b.root = afterRoot, afterRoot
	compare := func(g *realDataGuard, boundary string) map[string][]string {
		t.Helper()
		_, diff, err := g.check(t.Context(), boundary)
		if err == nil || diff == nil {
			t.Fatalf("changed tree omitted diagnostic: %+v, %v", diff, err)
		}
		if diff.Boundary != boundary {
			t.Fatalf("boundary=%q, want %q", diff.Boundary, boundary)
		}
		raw, err := json.Marshal(diff)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{root, "private-", body, strings.ToUpper(body),
			fmt.Sprintf("%x", sha256.Sum256([]byte(body))), fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToUpper(body))))} {
			if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(secret)) {
				t.Fatal("diagnostic exposed synthetic private data")
			}
		}
		byType := make(map[string][]string)
		for _, change := range diff.Changes {
			byType[change.Kind] = append(byType[change.Kind], change.ID)
		}
		if len(byType["added"]) != 1 || len(byType["removed"]) != 1 ||
			len(byType["metadata"]) != 1 || len(byType["content"]) != 1 || len(byType) != 4 {
			t.Fatalf("wrong classifications: %+v", byType)
		}
		if byType["content"][0] == "" {
			t.Fatal("missing entry token")
		}
		return byType
	}
	first := compare(a, "case:synthetic")
	if same := compare(a, "suite-final"); !reflect.DeepEqual(first, same) {
		t.Fatal("entry tokens could not be correlated within a run")
	}
	if other := compare(b, "suite-final"); first["content"][0] == other["content"][0] {
		t.Fatal("entry token stayed stable across runs")
	}
	a.root = root
	if _, diff, err := a.check(t.Context(), "suite-final"); err != nil || diff != nil || !a.incomplete {
		t.Fatalf("a later matching snapshot cannot erase a previous failure: %+v, %v", diff, err)
	}
}

func TestRealDataDiagnosticDoesNotExposeReadErrors(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	protected := filepath.Join(root, "private-protected")
	g, err := newRealDataGuard(t.Context(), protected)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(protected, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, diff, err := g.check(t.Context(), "suite-final"); err == nil || diff != nil || strings.Contains(err.Error(), "private-protected") {
		t.Fatalf("unexpected diagnostic for failed read: %+v, %v", diff, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, diff, err := g.check(ctx, "suite-final"); !errors.Is(err, context.Canceled) || diff != nil {
		t.Fatalf("canceled guard did not fail closed: %+v, %v", diff, err)
	}
}
