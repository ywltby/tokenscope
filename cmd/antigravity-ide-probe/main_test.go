package main

import (
	"bytes"
	"encoding/json"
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
	if run(t.Context(), []string{"-conversations", dir}, nil, &buf) == 0 {
		t.Fatal("implicit access")
	}
	buf.Reset()
	if run(t.Context(), []string{"-inspect", "-conversations", dir}, nil, &buf) != 0 {
		t.Fatal(buf.String())
	}
	if !strings.Contains(buf.String(), `"IDMatches":1`) || strings.Contains(buf.String(), "secret") || strings.Contains(buf.String(), root) {
		t.Fatal("bad report")
	}
	buf.Reset()
	if err := os.WriteFile(filepath.Join(root, "product.json"), []byte(`{"ideVersion":"2.23.0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if run(t.Context(), []string{"-inspect", "-conversations", dir, "-app", root}, nil, &buf) == 0 || strings.Contains(buf.String(), "IDMatches") {
		t.Fatal("wrong installation accepted")
	}
}
func TestVerifyProjection(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata/fixtures/antigravity-ide/retries.json"))
	if err != nil {
		t.Fatal(err)
	}
	var jsonLine, buf bytes.Buffer
	if err = json.Compact(&jsonLine, raw); err != nil {
		t.Fatal(err)
	}
	line := jsonLine.String() + "\n"
	if run(t.Context(), []string{"-compare"}, strings.NewReader(line+line), &buf) != 0 || !strings.Contains(buf.String(), `"Responses":4`) {
		t.Fatalf("identical projections: %s", buf.String())
	}
	for _, different := range []string{"", strings.Replace(line, `"D"`, `"another"`, 1), strings.Replace(line, "02:00:03Z", "02:00:04Z", 1)} {
		buf.Reset()
		if run(t.Context(), []string{"-compare"}, strings.NewReader(line+different), &buf) == 0 || strings.Contains(buf.String(), "another") {
			t.Fatal("unpaired or different response accepted")
		}
	}
	buf.Reset()
	if run(t.Context(), []string{"-verify"}, strings.NewReader(line+line), &buf) != 0 {
		t.Fatal(buf.String())
	}
	if !strings.Contains(buf.String(), `"Responses":4`) || !strings.Contains(buf.String(), `"Tokens":"125"`) || strings.Contains(buf.String(), "fixture") {
		t.Fatal(buf.String())
	}
	for _, invalid := range []string{"", line + "secret", "{}", "null", strings.Replace(line, "InputTokens", "unexpectedPrivateField", 1), strings.Replace(line, `"Index":0`, `"Index":1,"Index":0`, 1)} {
		buf.Reset()
		if run(t.Context(), []string{"-verify"}, strings.NewReader(invalid), &buf) == 0 || strings.Contains(buf.String(), "secret") || strings.Contains(buf.String(), "Responses") {
			t.Fatal("failed open or leaked data")
		}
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
	if run(t.Context(), []string{"-direct", "-conversations", dir}, nil, &buf) != 0 {
		t.Fatal(buf.String())
	}
	if !strings.Contains(buf.String(), `"Responses":1`) || !strings.Contains(buf.String(), `"Tokens":"117"`) ||
		strings.Contains(buf.String(), "fixture-direct") || strings.Contains(buf.String(), root) {
		t.Fatal("bad direct report")
	}
	buf.Reset()
	if run(t.Context(), []string{"-direct", "-conversations", dir, "-inspect"}, nil, &buf) == 0 || strings.Contains(buf.String(), "Responses") {
		t.Fatal("ambiguous mode accepted")
	}
}

func TestReportsOnlyInstallationDigests(t *testing.T) {
	app := testutil.RecycledTempDir(t)
	for name, contents := range map[string]string{"product.json": `{"ideVersion":"1.16.5"}`, "extensions/antigravity/dist/extension.js": "dummy", "extensions/antigravity/bin/language_server_windows_x64.exe": "dummy"} {
		path := filepath.Join(app, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	result := checkInstall(t.Context(), app)
	if result == nil || result.KnownPrefixes || len(result.ExtensionSHA256) != 64 || len(result.ServiceSHA256) != 64 {
		t.Fatal(result)
	}
}
