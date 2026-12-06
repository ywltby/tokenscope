//go:build windows && acceptance

package main

import (
	"os"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestIsolatedSingleInstanceWakesOwnerWithoutAddingFiles(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	activated := make(chan struct{}, 1)
	release, owner, err := lockIsolatedInstance(root, func() { activated <- struct{}{} })
	if err != nil || !owner {
		t.Fatalf("first instance: owner=%v err=%v", owner, err)
	}
	defer release()
	release2, owner2, err := lockIsolatedInstance(root, func() { t.Error("secondary registered window callback") })
	if release2 != nil {
		defer release2()
	}
	if err != nil || owner2 {
		t.Fatalf("second instance: owner=%v err=%v", owner2, err)
	}
	select {
	case <-activated:
	case <-time.After(3 * time.Second):
		t.Fatal("primary instance did not receive the activation")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("isolated single instance added files: %v %v", entries, err)
	}
}
