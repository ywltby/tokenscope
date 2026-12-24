package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestOptInAndBoundaries(t *testing.T) {
	var buf bytes.Buffer
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "conversations")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret.pb"), []byte{0x0a, 0x06, 's', 'e', 'c', 'r', 'e', 't'}, 0600); err != nil {
		t.Fatal(err)
	}
	if run(t.Context(), []string{"-conversations", dir}, &buf) == 0 {
		t.Fatal("implicit access")
	}
	buf.Reset()
	if run(t.Context(), []string{"-inspect", "-conversations", dir}, &buf) != 0 {
		t.Fatal(buf.String())
	}
	if !strings.Contains(buf.String(), `"IDMatches":1`) || strings.Contains(buf.String(), "secret") || strings.Contains(buf.String(), root) {
		t.Fatal("bad report")
	}
}

func TestDirectRead(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata/fixtures/antigravity-ide/direct.pb"))
	if err != nil {
		t.Fatal(err)
	}
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "conversations")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-direct.pb"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if run(t.Context(), []string{"-direct", "-conversations", dir}, &buf) != 0 {
		t.Fatal(buf.String())
	}
	if !strings.Contains(buf.String(), `"Responses":1`) || !strings.Contains(buf.String(), `"Tokens":"117"`) ||
		strings.Contains(buf.String(), "fixture-direct") || strings.Contains(buf.String(), root) {
		t.Fatal("bad direct report")
	}
	buf.Reset()
	if run(t.Context(), []string{"-direct", "-conversations", dir, "-inspect"}, &buf) == 0 || strings.Contains(buf.String(), "Responses") {
		t.Fatal("ambiguous mode accepted")
	}
}
