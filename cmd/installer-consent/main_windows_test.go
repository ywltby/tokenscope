package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestInstallerConnection(t *testing.T) {
	// The child only sees a synthetic user profile and anonymous events.
	if os.Getenv("TS_TEST_CONSENT_CHILD") == "1" && len(os.Args) == 9 && os.Args[2] == "--" {
		os.Exit(run(os.Args[3:]))
	}
	if run([]string{"accept"}) == 0 {
		t.Fatal("invalid standalone invocation")
	}
	for _, mode := range []string{"commit", "cancel", "early", "revoked", "fresh", "unchecked", "premature", "prechecked"} {
		t.Run(mode, func(t *testing.T) {
			home := testutil.RecycledTempDir(t)
			path := filepath.Join(home, ".tokenscope", "settings.toml")
			fresh := mode == "fresh" || mode == "unchecked" || mode == "premature" || mode == "prechecked"
			if !fresh {
				if err := settings.AcceptPrivacyPolicy(path); err != nil {
					t.Fatal(err)
				}
			}
			var events [6]windows.Handle
			args := []string{"-test.run=^TestInstallerConnection$", "--"}
			for i, manual := range []uint32{1, 0, 1, 0, 1, 0} {
				h, err := windows.CreateEvent(nil, manual, 0, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer windows.CloseHandle(h)
				events[i] = h
				args = append(args, strconv.FormatUint(uint64(h), 10))
			}
			ready, commit, cancel := events[0], events[1], events[2]
			need, accept := events[4], events[5]
			if mode == "prechecked" {
				if err := windows.SetEvent(accept); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "early" {
				if err := windows.SetEvent(commit); err != nil {
					t.Fatal(err)
				}
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
			defer stop()
			cmd := exec.CommandContext(ctx, exe, args...)
			cmd.Env = append(os.Environ(), "USERPROFILE="+home, "TS_TEST_CONSENT_CHILD=1")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					stop()
					_ = cmd.Wait()
				}
			}()
			expected := 2
			if fresh && mode != "prechecked" {
				if n, err := windows.WaitForSingleObject(need, 10000); err != nil || n != windows.WAIT_OBJECT_0 {
					t.Fatal("missing license page request", n, err)
				}
				if n, err := windows.WaitForSingleObject(ready, 0); err != nil || n != uint32(windows.WAIT_TIMEOUT) {
					t.Fatal("ready before acceptance")
				}
				signal := accept
				switch mode {
				case "unchecked":
					signal, expected = cancel, 1
				case "premature":
					signal = commit
				}
				if err := windows.SetEvent(signal); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "fresh" || (!fresh && mode != "early") {
				if n, err := windows.WaitForSingleObject(ready, 10000); err != nil || n != windows.WAIT_OBJECT_0 {
					t.Fatal("no ready signal", n, err)
				}
				if err := windows.ResetEvent(ready); err != nil {
					t.Fatal(err)
				}
				if fresh {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatal("wrote before installation")
					}
				}
				signal := commit
				expected = 0
				switch mode {
				case "cancel":
					signal, expected = cancel, 1
				case "revoked":
					expected = 3
					if err := os.WriteFile(path, []byte("privacy_policy_accepted = false\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := windows.SetEvent(signal); err != nil {
					t.Fatal(err)
				}
			}
			err = cmd.Wait()
			if cmd.ProcessState.ExitCode() != expected {
				t.Fatalf("exit %d, expected %d: %v", cmd.ProcessState.ExitCode(), expected, err)
			}
			if fresh {
				check, e := settings.PeekConsent(path)
				if e != nil || (check.State == settings.ConsentGranted) != (mode == "fresh") {
					t.Fatal("unexpected persistent consent", check, e)
				}
			}
			if n, err := windows.WaitForSingleObject(ready, 0); err != nil || (n == windows.WAIT_OBJECT_0) != (mode == "commit" || mode == "fresh") {
				t.Fatal("unexpected confirmation", n, err)
			}
		})
	}
}
