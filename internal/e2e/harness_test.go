package e2e

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestDriverDeniesInvalidRootAndOutsideEndpointBeforePreparingEvidence(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	valid := filepath.Join(dir, "root")
	if err := os.Mkdir(valid, 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside.sock")
	evidence := filepath.Join(dir, "not-created")
	for _, tc := range []struct{ root, endpoint string }{
		{filepath.Join(dir, "absent"), ""},
		{valid, outside},
	} {
		_, err := Run(t.Context(), Options{Repo: testutil.CheckoutRoot(t), Name: "ui-refresh", Root: tc.root, Endpoint: tc.endpoint, Out: evidence})
		if !errors.Is(err, ErrPreflight) {
			t.Fatalf("want first-stage preflight rejection for %q: %v", tc.root, err)
		}
	}
	for _, p := range []string{evidence, outside} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preflight created %q: %v", p, err)
		}
	}
}
