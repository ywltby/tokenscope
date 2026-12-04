package integration_test

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortCoreSuiteLedgerHasAllPinnedCasesAndNamedGoWitnesses(t *testing.T) {
	const pinnedInventory = "569a8a07d13b4bcc3ffe57fca680113920c4feb14e2eb4d3d23d4c5539ff8411"
	// Exact exclusions from live/private data use, not from regression testing.
	synthetic := map[string]bool{
		"ccs_history_delivery_reconciliation.rs": true, "ccs_schema_probe.rs": true,
		"perf_history_real.rs": true, "perf_real_data.rs": true,
		"pricing_live_sync.rs": true, "real_data_probe.rs": true, "workbuddy_real_reconciliation.rs": true,
	}
	b, err := os.ReadFile("port_coverage.tsv")
	if err != nil {
		t.Fatal(err)
	}
	ids, witnesses := map[string]bool{}, map[string]bool{}
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "|")
		if len(fields) != 5 || !strings.HasSuffix(fields[0], ".rs") || ids[fields[0]] {
			t.Fatalf("invalid or repeated suite on line %d: %s", i+1, line)
		}
		id, state := fields[0], fields[1]
		ids[id] = true
		if fields[3] == "" || fields[2] == "" || (state == "synthetic") != synthetic[id] ||
			state != "covered" && state != "synthetic" || state == "covered" && fields[4] != "-" || state == "synthetic" && fields[4] == "-" {
			t.Errorf("unclosed or undocumented migration in %s (%s): %s", id, state, fields[4])
		}
		for name := range strings.SplitSeq(fields[2], ",") {
			if !strings.HasPrefix(name, "Test") || !token.IsIdentifier(name) {
				t.Errorf("%s names an invalid Go witness %q", id, name)
			}
			witnesses[name] = true
		}
	}
	names := make([]string, 0, len(ids))
	for id := range ids {
		names = append(names, id)
	}
	slices.Sort(names)
	// SHA-256 of the sorted, newline-terminated basenames under the pinned
	// Rust tests directory. This works when Task 24 removes the Rust tree.
	if hash := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(names, "\n")+"\n"))); len(names) != 88 || hash != pinnedInventory {
		t.Fatalf("unexpected inventory: suites=%d SHA-256=%s", len(names), hash)
	}
	repo := testutil.CheckoutRoot(t)
	for _, scope := range []string{filepath.Join(repo, "internal", "core"), filepath.Join(repo, "cmd", "tokenscope")} {
		if err := filepath.WalkDir(scope, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, d := range f.Decls {
				if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil {
					delete(witnesses, fn.Name.Name)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(witnesses) != 0 {
		t.Fatalf("coverage ledger points to nonexistent test functions: %v", witnesses)
	}
}
