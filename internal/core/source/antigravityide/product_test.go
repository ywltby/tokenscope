package antigravityide

import (
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestDiscoverLegacyIDEConversations(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	dir := filepath.Join(root, "conversations")
	if err := os.MkdirAll(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("valid-one.pb", []byte("synthetic"))
	write("valid-two.pb", nil)
	write("bad name.pb", nil)
	write("not-a-conversation.txt", nil)
	write("nested/valid-three.pb", nil)
	files, diagnostics := Discover(root)
	if len(diagnostics) != 0 || len(files) != 2 {
		t.Fatalf("files=%v diagnostics=%v", files, diagnostics)
	}
	sort.Strings(files)
	if filepath.Base(files[0]) != "valid-one.pb" || filepath.Base(files[1]) != "valid-two.pb" {
		t.Fatalf("files=%v", files)
	}
	// A manually configured conversations directory is accepted once, not
	// as a root with another conversations directory below it.
	files, diagnostics = Discover(dir)
	if len(diagnostics) != 0 || len(files) != 2 {
		t.Fatalf("already-conversations root files=%v diagnostics=%v", files, diagnostics)
	}
	missing, diagnostics := Discover(filepath.Join(root, "absent"))
	if len(missing) != 0 || len(diagnostics) != 0 {
		t.Fatalf("missing root files=%v diagnostics=%v", missing, diagnostics)
	}
}

func TestParseConversationReturnsGroupEvidence(t *testing.T) {
	raw := synthConversation(t, synthCascade, "")
	_, rows, groups, err := ParseConversation(directContext(t.Context()), synthCascade, raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 6 || len(groups) == 0 {
		t.Fatalf("rows=%d groups=%v", len(rows), groups)
	}
	known := make(map[string]bool)
	for _, group := range groups {
		if !group.Detailed && len(group.ResponseIDs) != 1 {
			t.Fatalf("summary group %+v", group)
		}
		for _, id := range group.ResponseIDs {
			if known[id] {
				t.Fatalf("response %q appears in multiple groups", id)
			}
			known[id] = true
		}
	}
	if len(known) != len(rows) {
		t.Fatalf("group evidence rows=%d groups=%v", len(rows), groups)
	}
}
