//go:build windows && acceptance

package main_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestAcceptancePreflightRejectsBeforeSpawn(t *testing.T) {
	f := makePreflightInputs(t)
	for _, tc := range []struct {
		name, root, endpoint string
	}{
		{"missing-root", "", f.inside},
		{"protected-root", f.protected, f.inside},
		{"outside-endpoint", f.root, f.outside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := f.baseline(t)
			if _, err := acceptance.ValidateAcceptanceEnv(tc.root, tc.endpoint, acceptance.BeforeSpawn); err == nil {
				t.Fatal("driver preflight would allow a child to start")
			}
			assertSocketAbsent(t, f.inside)
			assertSocketAbsent(t, f.outside)
			after := f.fingerprints(t)
			assertFingerprints(t, "driver preflight", before, after)
			if !t.Failed() {
				t.Log("rejected before spawning a child; both endpoint paths absent; directory fingerprints unchanged")
			}
		})
	}
}

func TestAcceptancePreflightDirectLaunch(t *testing.T) {
	f := makePreflightInputs(t)
	exe := acceptanceExecutable(t, f.repo)

	for _, tc := range []struct {
		name, root, endpoint, diagnostic string
	}{
		{"missing-root-without-automation", "", "", "acceptance"},
		{"nonexistent-root-without-automation", filepath.Join(f.root, "not-created"), "", "acceptance"},
		{"protected-root-without-automation", f.protected, "", "acceptance"},
		{"outside-endpoint", f.root, f.outside, "endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline := f.baseline(t)
			beforeProfile, beforeRoot := baseline[0], baseline[1]
			ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			child := exec.CommandContext(ctx, exe)
			child.Dir = f.root
			child.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
			overrides := map[string]string{
				"USERPROFILE": f.profile, "HOME": f.profile, "APPDATA": f.profile, "LOCALAPPDATA": f.profile,
				"TMP": f.root, "TEMP": f.root, "TMPDIR": f.root, "TOKENSCOPE_ACCEPTANCE_ROOT": tc.root,
			}
			if tc.endpoint != "" {
				overrides["MYGO_AUTOMATION"] = tc.endpoint
			}
			child.Env = testEnvironment(overrides)
			code, sawWindow, output := runAndObserveWindows(t, child)
			if code != 2 || sawWindow || !strings.Contains(strings.ToLower(output), tc.diagnostic) ||
				strings.Contains(output, "panic:") {
				t.Errorf("direct launch exit=%d window=%v output=%q, want clean preflight exit 2 and no window", code, sawWindow, output)
			}
			assertSocketAbsent(t, f.inside)
			if tc.endpoint == "" {
				assertFingerprints(t, "invalid acceptance entry", baseline, f.fingerprints(t))
				assertSocketAbsent(t, f.outside)
			} else {
				// The unmodified plugin can bind before main when a caller
				// bypasses the driver. Only the synthetic outside path is
				// permitted to witness that behavior.
				info, err := os.Lstat(f.outside)
				if err != nil || info.Mode()&fs.ModeSocket == 0 {
					t.Errorf("missing original upstream init socket witness: info=%v err=%v", info, err)
				}
			}
			assertDirectoryUnchanged(t, "synthetic protected profile", beforeProfile, testFingerprint(t, f.profile))
			assertDirectoryUnchanged(t, "isolated business root", beforeRoot, testFingerprint(t, f.root))
			if !t.Failed() {
				t.Logf("direct exit=%d; no observed window; no lock/log/data changes; expected init socket=%v", code, tc.endpoint != "")
			}
		})
	}
}

// Keep the already-built application out of the disposable data fixture.
// The acceptance build step creates it before this test starts.
func acceptanceExecutable(t *testing.T, repo string) string {
	t.Helper()
	exe := filepath.Join(repo, "build", "acceptance", "tokenscope.exe")
	info, err := buildinfo.ReadFile(exe)
	if err != nil {
		t.Fatalf("read acceptance build metadata (build build/acceptance/tokenscope.exe first): %v", err)
	}
	settings := make(map[string]string, len(info.Settings))
	for _, kv := range info.Settings {
		settings[kv.Key] = kv.Value
	}
	if info.Path != "github.com/ywltby/tokenscope/cmd/tokenscope" ||
		settings["CGO_ENABLED"] != "0" || settings["-tags"] != "mygo_nowebview,acceptance" {
		t.Fatalf("unexpected acceptance executable: %s %v", info.Path, settings)
	}
	for _, d := range info.Deps {
		if d.Path == "github.com/egoist/mygo" && d.Version == "v0.11.1" && d.Replace == nil {
			return exe
		}
	}
	t.Fatal("acceptance executable must use unmodified MyGo v0.11.1")
	return ""
}

type preflightInputs struct {
	repo, fixture, profile, protected, root, inside, outside string
}

func makePreflightInputs(t *testing.T) preflightInputs {
	t.Helper()
	repo := testRepoRoot(t)
	fixture := preflightFixture(t, repo)
	profile := filepath.Join(fixture, "profile")
	protected := filepath.Join(profile, ".tokenscope")
	root := filepath.Join(fixture, "root")
	other := filepath.Join(fixture, "outside")
	for _, dir := range []string{protected, root, other} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "witness"), []byte("synthetic"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("USERPROFILE", profile)
	return preflightInputs{repo, fixture, profile, protected, root, filepath.Join(root, "t.sock"), filepath.Join(other, "o.sock")}
}

func (f preflightInputs) fingerprints(t *testing.T) [3]directoryFingerprint {
	t.Helper()
	return [3]directoryFingerprint{testFingerprint(t, f.profile), testFingerprint(t, f.root), testFingerprint(t, filepath.Dir(f.outside))}
}

// baseline confirms that fixture creation has settled before any preflight
// call. The after snapshot is compared exactly to the observed baseline.
func (f preflightInputs) baseline(t *testing.T) [3]directoryFingerprint {
	t.Helper()
	before, again := f.fingerprints(t), f.fingerprints(t)
	assertFingerprints(t, "fixture baseline", before, again)
	if t.Failed() {
		t.FailNow()
	}
	return again
}

func assertFingerprints(t *testing.T, stage string, before, after [3]directoryFingerprint) {
	t.Helper()
	for i, label := range [3]string{"synthetic profile", "isolated root", "outside endpoint directory"} {
		assertDirectoryUnchanged(t, stage+" "+label, before[i], after[i])
	}
}

func assertDirectoryUnchanged(t *testing.T, label string, before, after directoryFingerprint) {
	t.Helper()
	if diff := fingerprintDiff(before, after); diff != "" {
		t.Errorf("%s changed:\n%s", label, diff)
	}
}

func assertSocketAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("unexpected endpoint %s: %v", path, err)
	}
}

func runAndObserveWindows(t *testing.T, cmd *exec.Cmd) (code int, sawWindow bool, output string) {
	t.Helper()
	var capture bytes.Buffer
	cmd.Stdout, cmd.Stderr = &capture, &capture
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	user := windows.NewLazySystemDLL("user32.dll")
	enumWindows := user.NewProc("EnumWindows")
	owner := user.NewProc("GetWindowThreadProcessId")
	cb := windows.NewCallback(func(hwnd, _ uintptr) uintptr {
		var pid uint32
		owner.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if int(pid) == cmd.Process.Pid {
			sawWindow = true
		}
		return 1
	})
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		enumWindows.Call(cb, 0)
		select {
		case err := <-done:
			var status *exec.ExitError
			switch {
			case err == nil:
				return 0, sawWindow, capture.String()
			case errors.As(err, &status):
				return status.ExitCode(), sawWindow, capture.String()
			default:
				t.Fatalf("wait for acceptance binary: %v", err)
			}
		case <-tick.C:
		}
	}
}

func testRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func preflightFixture(t *testing.T, repo string) string {
	t.Helper()
	parent := testutil.GoFixtureParent(repo)
	for _, output := range []string{filepath.Dir(parent), parent} {
		if err := os.Mkdir(output, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			t.Fatal(err)
		}
		got, err := filepath.EvalSymlinks(output)
		if err != nil || !strings.EqualFold(got, output) {
			t.Fatalf("refusing redirected fixture parent %s: %q, %v", output, got, err)
		}
	}
	dir, err := os.MkdirTemp(parent, "ts-go-preflight-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("retained failed preflight fixture: %s", dir)
			return
		}
		recycle := `from pathlib import Path
import sys
sys.path.insert(0, str(Path.cwd() / "scripts"))
from run_rust_tests import _cleanup
_cleanup(Path(sys.argv[1]), Path(sys.argv[2]))
print("Verified Windows Recycle Bin entry:", sys.argv[1])
`
		cmd := exec.Command("python", "-B", "-X", "utf8", "-c", recycle, dir, parent)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("recycle failed (retained fixture %s): %v\n%s", dir, err, out)
			return
		}
		t.Log(strings.TrimSpace(string(out)))
	})
	return dir
}

func testEnvironment(overrides map[string]string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, found := overrides[strings.ToUpper(key)]; !found && !strings.EqualFold(key, "MYGO_AUTOMATION") {
			env = append(env, entry)
		}
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}

type directoryFingerprint map[string]fingerprintEntry

type fingerprintEntry struct {
	Mode       string
	Size       int64
	ModifiedNS int64
	SHA256     string
}

func fingerprintDiff(before, after directoryFingerprint) string {
	paths := make([]string, 0, len(before)+len(after))
	for path := range before {
		paths = append(paths, path)
	}
	for path := range after {
		if _, known := before[path]; !known {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	var out strings.Builder
	for _, path := range paths {
		a, was := before[path]
		b, now := after[path]
		if was == now && a == b {
			continue
		}
		fmt.Fprintf(&out, "%q\n  before: present=%t mode=%q size=%d modified_ns=%d sha256=%q\n  after:  present=%t mode=%q size=%d modified_ns=%d sha256=%q\n",
			path, was, a.Mode, a.Size, a.ModifiedNS, a.SHA256, now, b.Mode, b.Size, b.ModifiedNS, b.SHA256)
	}
	return out.String()
}

func testFingerprint(t *testing.T, root string) directoryFingerprint {
	t.Helper()
	out := make(directoryFingerprint)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entry, err := readFingerprintEntry(path)
		if err != nil {
			return err
		}
		out[rel] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A Windows directory enumeration can still describe a newly created directory
// at its creation timestamp after a witness file has been written inside it.
// Query the entry through its own handle and never follow reparse points.
func readFingerprintEntry(path string) (fingerprintEntry, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fingerprintEntry{}, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return fingerprintEntry{}, err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fingerprintEntry{}, err
	}
	entry := fingerprintEntry{Mode: info.Mode().String(), Size: info.Size(), ModifiedNS: info.ModTime().UnixNano()}
	if info.Mode().IsRegular() {
		attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
		if !ok || attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return fingerprintEntry{}, fmt.Errorf("cannot hash a regular fixture file without safe attributes: %s", path)
		}
		sum := sha256.New()
		if _, err := io.Copy(sum, f); err != nil {
			return fingerprintEntry{}, err
		}
		entry.SHA256 = fmt.Sprintf("%x", sum.Sum(nil))
	}
	return entry, nil
}
