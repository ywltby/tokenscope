package discovery

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestSharedOpenAcceptanceInputChecksTheActualFile(t *testing.T) {
	fixture := testutil.RecycledTempDir(t)
	boundary, other := filepath.Join(fixture, "allowed"), filepath.Join(fixture, "outside")
	holder, actual := filepath.Join(boundary, "holder"), filepath.Join(boundary, "actual")
	for _, dir := range []string{holder, actual, other} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	const insideText = "valid synthetic log\r\n"
	safe, outside := filepath.Join(actual, "events.jsonl"), filepath.Join(other, "events.jsonl")
	for path, content := range map[string]string{safe: insideText, outside: "outside synthetic log\r\n"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	internal, external := filepath.Join(holder, "inside-alias"), filepath.Join(holder, "outside-alias")
	makeLedgerDirectoryAlias(t, internal, actual)
	makeLedgerDirectoryAlias(t, external, other)
	hardLink := filepath.Join(holder, "hard-link.jsonl")
	if err := os.Link(outside, hardLink); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{safe, filepath.Join(internal, "events.jsonl")} {
		f, err := OpenAcceptanceInput(p, boundary)
		if err != nil {
			t.Fatalf("open validated %q: %v", p, err)
		}
		b, readErr := io.ReadAll(f)
		closeErr := f.Close()
		if readErr != nil || closeErr != nil || string(b) != insideText {
			t.Fatalf("validated read = %q, error %v, close %v", b, readErr, closeErr)
		}
	}
	sep := string(filepath.Separator)
	for _, p := range []string{outside, filepath.Join(external, "events.jsonl"), boundary + sep + ".." + sep + "outside" + sep + "events.jsonl"} {
		f, err := OpenAcceptanceInput(p, boundary)
		if f != nil || !errors.Is(err, errAcceptanceEscape) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("outside path got reader %v, error %v", f, err)
		}
	}
	for _, tt := range []struct {
		path    string
		wantErr error
		message string
	}{
		{hardLink, nil, "hard-linked"},
		{actual, fs.ErrInvalid, ""},
		{filepath.Join(actual, "missing.jsonl"), fs.ErrNotExist, ""},
	} {
		f, err := OpenAcceptanceInput(tt.path, boundary)
		if f != nil || err == nil || (tt.wantErr != nil && !errors.Is(err, tt.wantErr)) ||
			(tt.message != "" && !strings.Contains(err.Error(), tt.message)) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("%q got reader %v, error %v", tt.path, f, err)
		}
	}
}
