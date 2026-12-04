package views

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

// Keep one ledger row per legacy contract, in source order. Do not count
// assertions or paths as extra contracts.
func TestNativeContractLedgerMatchesLegacyList(t *testing.T) {
	root := testutil.CheckoutRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "frontend", "scripts", "contracts", "interaction-contracts.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	_, tail, ok := strings.Cut(string(raw), "export const REQUIRED_CONTRACTS = [")
	if !ok {
		t.Fatal("missing legacy contract declaration")
	}
	body, _, ok := strings.Cut(tail, "];")
	if !ok {
		t.Fatal("missing legacy contract terminator")
	}
	expr := regexp.MustCompile(`(?m)^\s*"([a-z0-9_]+)",`)
	var want, got []string
	for _, m := range expr.FindAllStringSubmatch(body, -1) {
		want = append(want, m[1])
	}
	if len(want) != 39 {
		t.Fatalf("want 39 independent legacy contracts, got %d", len(want))
	}
	manifest, err := os.Open("interaction-contracts.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer manifest.Close()
	scan := bufio.NewScanner(manifest)
	for scan.Scan() {
		row := strings.Split(scan.Text(), "\t")
		if len(row) != 3 || row[2] == "" {
			t.Fatalf("invalid ledger row: %q", scan.Text())
		}
		got = append(got, row[0])
		for _, test := range strings.Split(row[1], ";") {
			pkg, name, ok := strings.Cut(test, ":")
			if !ok || !declaresTest(t, filepath.Join(root, filepath.FromSlash(pkg)), name) {
				t.Errorf("%s refers to missing test %s", row[0], test)
			}
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(want, got) {
		t.Fatalf("ledger entries differ from source: %v", got)
	}
}

func declaresTest(t *testing.T, dir, name string) bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if f, ok := d.(*ast.FuncDecl); ok && f.Recv == nil && f.Name.Name == name {
				return true
			}
		}
	}
	return false
}
