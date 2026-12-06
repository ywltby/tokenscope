package report

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestViewCacheRoundTripOpaqueJSONAndMissingVsCorrupt(t *testing.T) {
	temp := testutil.RecycledTempDir(t)
	path := ViewCachePath(temp)
	if got, err := LoadViewCache(path, temp); got != nil || err != nil {
		t.Fatalf("missing = %s, %v", got, err)
	}
	want := json.RawMessage("{\"v\":31,\"unknown\":{\"value\":0.1234567890123456789,\"tokens\":\"18446744073709551615\"},\"report\":{\"groups\":[]}}")
	if err := SaveViewCache(path, want, temp); err != nil {
		t.Fatal(err)
	}
	got, err := LoadViewCache(path, temp)
	var compact bytes.Buffer
	if err != nil || json.Compact(&compact, got) != nil || !bytes.Equal(compact.Bytes(), want) {
		t.Fatalf("opaque view roundtrip got %s, %v want %s", got, err, want)
	}
	if err := SaveViewCache(path, json.RawMessage("{malformed"), temp); err == nil {
		t.Fatal("malformed JSON unexpectedly saved")
	}
	if after, err := LoadViewCache(path, temp); err != nil || !bytes.Equal(after, got) {
		t.Fatalf("malformed replacement changed persisted payload %s, %v", after, err)
	}
	if err := SaveViewCache(path, json.RawMessage("null"), temp); err != nil {
		t.Fatal(err)
	}
	if actual, err := LoadViewCache(path, temp); err != nil || string(actual) != "null" {
		t.Fatalf("JSON null is different from a missing file: %q, %v", actual, err)
	}
	if err := os.WriteFile(path, []byte("{\"bad\":"), 0o600); err != nil {
		t.Fatal(err)
	}
	if raw, err := LoadViewCache(path, temp); raw != nil || err == nil || !strings.Contains(err.Error(), "视图快照解析失败") {
		t.Fatalf("existing corrupt file should report parse failure: %s, %v", raw, err)
	}
}

func TestViewCacheScopedRejectsOutsideRoot(t *testing.T) {
	temp := testutil.RecycledTempDir(t)
	isolated := filepath.Join(temp, "scope")
	if err := os.Mkdir(isolated, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := ViewCachePath(temp)
	witness := []byte("{\"fixture\":\"untouched\"}")
	if err := os.WriteFile(outside, witness, 0o600); err != nil {
		t.Fatal(err)
	}
	if actual, err := LoadViewCache(outside, isolated); actual != nil || err == nil {
		t.Fatalf("out-of-scope read = %s, %v", actual, err)
	}
	if err := SaveViewCache(outside, json.RawMessage("null"), isolated); err == nil {
		t.Fatal("out-of-scope write unexpectedly allowed")
	}
	if actual, err := os.ReadFile(outside); err != nil || !bytes.Equal(actual, witness) {
		t.Fatalf("out-of-scope witness changed: %s %v", actual, err)
	}
}
