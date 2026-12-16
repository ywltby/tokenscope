package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParallelFixturesShareWorkerAndHaveIndependentReceipts(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows Recycle Bin")
	}
	var paths [6]string
	var pids [6]int
	t.Run("fixtures", func(t *testing.T) {
		for i := range paths {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				paths[i] = RecycledTempDir(t)
				worker.mu.Lock()
				pids[i] = worker.cmd.Process.Pid
				worker.mu.Unlock()
			})
		}
	})
	if t.Failed() {
		return
	}
	seen := make(map[string]bool)
	for i, path := range paths {
		if seen[path] || pids[i] != pids[0] {
			t.Fatalf("fixture isolation or process reuse failed: %v, %v", paths, pids)
		}
		seen[path] = true
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("receipt returned before fixture left %q: %v", path, err)
		}
	}
}

func TestWorkerFailureDoesNotReplayRequests(t *testing.T) {
	for _, test := range []struct {
		name, code, want string
		timeout          time.Duration
	}{
		{"eof", "import sys; sys.stdin.readline()", "EOF", 10 * time.Second},
		{"mismatch", `input(); print('{"request":"another","ok":true}', flush=True)`, "mismatch", 10 * time.Second},
		{"blocked", "import sys; sys.stdin.read()", "timeout", 250 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			var child fixtureRecycler
			cmd := exec.Command("python", "-B", "-X", "utf8", "-c", test.code)
			if err := child.start(cmd); err != nil {
				t.Fatal(err)
			}
			err := child.exchange("recycle ts-go-123", test.timeout)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %s, got %v", test.want, err)
			}
			if child.cmd != nil || cmd.ProcessState == nil {
				t.Fatal("broken worker was not reaped")
			}
		})
	}
}
