package deepseekharness

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestDiscoverGenerationsAndOptionalSQLite(t *testing.T) {
	anchor := testutil.RecycledTempDir(t)
	root := filepath.Join(anchor, "sessions")
	if files, sqlite, warnings := Discover(root, anchor); len(files) != 0 || sqlite || len(warnings) != 0 {
		t.Fatalf("missing root %v %v %v", files, sqlite, warnings)
	}
	put := func(name string) string {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	put(".segments/sessions.sqlite")
	put(".segments/decoy/session.jsonl")
	if files, sqlite, warnings := Discover(root, anchor); len(files) != 0 || !sqlite || len(warnings) != 0 {
		t.Fatalf("sqlite only %v %v %v", files, sqlite, warnings)
	}
	put("slug/id/session.jsonl")
	put("slug/id/session.v3.jsonl.zstd")
	put("slug/id/session.v4.jsonl")
	best := put("slug/id/session.v4.jsonl.zstd")
	put("slug/id/session.v05.jsonl")
	put("slug/id/session.lock")
	decoy := put("slug/id/more/session.jsonl")
	put("slug/id/foo.jsonl")
	second := put("slug/other/session.jsonl")
	for _, scope := range []string{"", anchor} {
		files, sqlite, warnings := Discover(root, scope)
		if len(files) != 2 || files[0] != best || files[1] != second || !sqlite || len(warnings) != 1 {
			t.Fatalf("generation selection %v %v %v", files, sqlite, warnings)
		}
		f, err := OpenInput(best, root, scope)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		if f, err := OpenInput(decoy, root, scope); err == nil {
			f.Close()
			t.Fatal("opened deeper layout")
		}
	}
	if f, err := OpenInput(second, root, filepath.Join(anchor, "other")); err == nil {
		f.Close()
		t.Fatal("outside acceptance scope")
	}
}
