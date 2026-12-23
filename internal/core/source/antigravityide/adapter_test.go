package antigravityide

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestInspectFrozenFilesOnly(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	root := filepath.Join(dir, "conversations")
	if _, err := Inspect(t.Context(), root); err == nil {
		t.Fatal("missing root")
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	private := "private-session"
	for name, data := range map[string][]byte{
		private + ".pb": append([]byte{10, byte(len(private))}, private...),
		"malformed.pb":  {10, 22, 4},
		"other.pb":      {0x1f, 0x8b, 8},
		"skip.txt":      {8, 0},
	} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "not-a-file.pb"), 0700); err != nil {
		t.Fatal(err)
	}
	a, err := Inspect(t.Context(), root)
	if err != nil || a.Files != 3 || a.Wire != 1 || a.Opaque != 1 || a.Gzip != 1 || a.IDMatches != 1 {
		t.Fatal(a, err)
	}
	data, _ := json.Marshal(a)
	if bytes.Contains(data, []byte(private)) || strings.Contains(string(data), dir) {
		t.Fatal("printed private identifier")
	}
	if _, err := Inspect(t.Context(), dir); err == nil {
		t.Fatal("broader root allowed")
	}
}
func TestSessionNames(t *testing.T) {
	for _, s := range []string{"", "bad/id.pb", "..pb", "../a.pb", "a.pb.bak", "a:b.pb", "other..pb", strings.Repeat("a", 513) + ".pb"} {
		if sessionName(s) != "" {
			t.Error(s)
		}
	}
	if sessionName("abc-123.pb") != "abc-123" {
		t.Fatal("valid session rejected")
	}
}
func TestRefuseChangedInput(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	path := filepath.Join(dir, "s.pb")
	if err := os.WriteFile(path, []byte{8, 2}, 0600); err != nil {
		t.Fatal(err)
	}
	err := WithStableFile(t.Context(), path, 2, func(data []byte) error {
		if !bytes.Equal(data, []byte{8, 2}) {
			t.Fatal("wrong snapshot")
		}
		data[0] = 9
		return nil
	})
	if err == nil {
		t.Fatal("mutated snapshot accepted")
	}
	if err := WithStableFile(t.Context(), path, 1, func([]byte) error { t.Fatal("ignored limit"); return nil }); err == nil {
		t.Fatal("ignored limit")
	}
}
