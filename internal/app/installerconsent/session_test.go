package installerconsent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestDecisionBelongsToOneInstallation(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "new", "settings.toml")
	review := func(accept bool) func() bool { return func() bool { return accept } }
	var empty Session
	if empty.Commit() == nil {
		t.Fatal("commit before review")
	}
	s, err := Review(path, review(false))
	if !errors.Is(err, ErrDeclined) || s != nil {
		t.Fatal("decline allowed", err)
	}
	s, err = Review(path, review(true))
	if err != nil {
		t.Fatal(err)
	}
	s.Cancel()
	if s.Commit() == nil {
		t.Fatal("cancelled install committed")
	}
	if _, err = os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("review created data", err)
	}
	s, err = Review(path, review(true))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Commit(); err != nil {
		t.Fatal(err)
	}
	if s.Commit() == nil {
		t.Fatal("duplicate commit")
	}
	existing, err := Review(path, func() bool { t.Fatal("prompted twice"); return false })
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(path)
	if err = existing.Commit(); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	if !os.SameFile(before, after) {
		t.Fatal("valid settings rewritten")
	}
	reuse, err := Review(path, review(false))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("privacy_policy_accepted=false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = reuse.Commit(); !errors.Is(err, settings.ErrConsentChanged) {
		t.Fatal("revocation bypassed", err)
	}
}

func TestFailedCommitDoesNotOverwriteSettings(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	put := func(text string) {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("privacy_policy_accepted=false\n")
	s, err := Review(path, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	put("bad = [")
	if s.Commit() == nil {
		t.Fatal("saved over broken settings")
	}
	if b, _ := os.ReadFile(path); string(b) != "bad = [" {
		t.Fatal("damaged settings replaced")
	}
	put("privacy_policy_accepted=false\ntimezone='UTC'\n")
	if err = s.Commit(); err != nil {
		t.Fatal("retry failed", err)
	}
}
