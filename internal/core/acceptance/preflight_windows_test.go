package acceptance

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestValidateProtectedRootEvenWithOverriddenProfile(t *testing.T) {
	profile, err := windows.KnownFolderPath(windows.FOLDERID_Profile, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		t.Fatal(err)
	}
	synthetic := testutil.RecycledTempDir(t)
	t.Setenv("USERPROFILE", synthetic)
	customDB := filepath.Join(synthetic, "alternate", "renamed.db")
	t.Setenv("ZCODE_SESSION_DB_PATH", customDB)
	t.Setenv("DSH_HOME", "~/dsh-custom")
	t.Setenv("MIMOCODE_HOME", filepath.Join(synthetic, "mimo-custom"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(synthetic, "xdg"))
	// Only exercise lexical rejection of the OS-owned paths. Do not stat,
	// open, or create anything at these paths.
	for _, raw := range []string{
		filepath.Join(profile, ".tokenscope"),
		filepath.Join(profile, ".claude", "fixture"),
		filepath.Join(profile, ".codex"),
		filepath.Join(profile, ".cc-switch"),
		filepath.Join(profile, ".workbuddy"),
		filepath.Join(profile, ".workbuddy-ai"),
		filepath.Join(synthetic, ".codebuddy", "projects"),
		filepath.Join(profile, ".zcode"), filepath.Join(synthetic, ".dsh"), filepath.Join(synthetic, "dsh-custom"),
		filepath.Join(profile, ".local", "share", "mimocode"),
		filepath.Join(profile, ".local", "share", "opencode"),
		filepath.Join(synthetic, "xdg", "opencode"),
		filepath.Join(synthetic, "mimo-custom", "data", "mimocode.db"),
		filepath.Join(synthetic, "xdg", "mimocode"),
		customDB,
		customDB + "-wal",
		customDB + "-shm",
		customDB + "-journal",
		filepath.Dir(customDB),
		filepath.Join(profile, ".gemini"),
		filepath.Join(profile, ".gemini", "antigravity", "conversations"),
		filepath.Join(synthetic, ".gemini", "antigravity", "conversations"),
		filepath.Join(profile, ".qoder"),
		filepath.Join(profile, ".qoder-cn"),
		profile,
		filepath.Join(synthetic, ".tokenscope"),
	} {
		if rejected, err := ValidateAcceptanceEnv(raw, "", BeforeSpawn); err == nil ||
			!strings.Contains(err.Error(), "protected path") || rejected != (Config{}) {
			t.Fatalf("expected protected-path rejection, got %+v, %v", rejected, err)
		}
	}
}

func TestPaddedDatabaseOverridesAreProtectedBeforeAcceptingRoots(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for _, key := range []string{"ZCODE_SESSION_DB_PATH", "ZCODE_SESSION_DB", "MIMOCODE_DB", "OPENCODE_DB"} {
		t.Run(key, func(t *testing.T) {
			db := filepath.Join(root, "custom database.sqlite")
			t.Setenv(key, " \t"+db+"\u00a0")
			for _, path := range []string{root, db, db + "-wal", db + "-shm", db + "-journal"} {
				if _, err := ValidateAcceptanceEnv(path, "", BeforeSpawn); err == nil || !strings.Contains(err.Error(), "protected path") {
					t.Errorf("%q: expected protected-path rejection, got %v", path, err)
				}
			}
			if _, err := CheckOutputDirectory(root); err == nil || !strings.Contains(err.Error(), "protected directory") {
				t.Errorf("%q: expected protected output rejection, got %v", root, err)
			}
		})
	}
}

func TestValidateCodeBuddyConfigOverrideProtectsRootAndDescendants(t *testing.T) {
	fixture := testutil.RecycledTempDir(t)
	app := filepath.Join(fixture, "override")
	t.Setenv("CODEBUDDY_CONFIG_DIR", app)
	for _, root := range []string{fixture, app, filepath.Join(app, "projects")} {
		if _, err := ValidateAcceptanceEnv(root, "", BeforeSpawn); err == nil || !strings.Contains(err.Error(), "protected path") {
			t.Fatalf("%q: expected CodeBuddy overlap rejection, got %v", root, err)
		}
	}
}

func TestCodeBuddyOverrideProtectsPhysicalPathBelowDirectoryAlias(t *testing.T) {
	fixture := testutil.RecycledTempDir(t)
	actual := filepath.Join(fixture, "actual")
	alias := filepath.Join(fixture, "alias")
	if err := os.Mkdir(actual, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actual, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEBUDDY_CONFIG_DIR", filepath.Join(alias, "missing", "profile"))
	for _, dir := range []string{actual, filepath.Join(actual, "missing", "profile", "projects")} {
		if _, err := CheckOutputDirectory(dir); err == nil || !strings.Contains(err.Error(), "protected directory") {
			t.Fatalf("%q: expected physical CodeBuddy overlap rejection, got %v", dir, err)
		}
	}
}

func TestValidateSocketOnlyInVerifiedRootAndAppropriatePhase(t *testing.T) {
	fixture := testutil.RecycledTempDir(t)
	root := filepath.Join(fixture, "root")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	endpoint := filepath.Join(root, "ok.sock")
	for _, mode := range []Mode{BeforeSpawn, AfterPluginInit} {
		if cfg, err := ValidateAcceptanceEnv(root, "", mode); err != nil ||
			cfg.Endpoint != "" || !strings.EqualFold(cfg.Root, root) {
			t.Fatalf("optional endpoint on isolated root: %+v, %v", cfg, err)
		}
		for _, path := range []string{
			"relative.sock", "tcp:127.0.0.1:0", "@abstract", filepath.Join(fixture, "out.sock"),
			filepath.Join(root, "absent", "out.sock"), filepath.Join(root, "ab:stream"),
		} {
			if cfg, err := ValidateAcceptanceEnv(root, path, mode); err == nil {
				t.Fatalf("unsafe endpoint %q accepted: %+v", path, cfg)
			}
		}
	}
	if cfg, err := ValidateAcceptanceEnv(root, endpoint, BeforeSpawn); err != nil ||
		!strings.EqualFold(cfg.Endpoint, endpoint) {
		t.Fatalf("pre-spawn endpoint %+v, %v", cfg, err)
	}
	if _, err := os.Lstat(endpoint); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pre-spawn created or opened endpoint: %v", err)
	}
	if cfg, err := ValidateAcceptanceEnv(root, endpoint, AfterPluginInit); err == nil {
		t.Fatalf("post-init accepted a missing endpoint: %+v", cfg)
	}
	if err := os.WriteFile(filepath.Join(root, "regular"), []byte("witness"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{BeforeSpawn, AfterPluginInit} {
		if cfg, err := ValidateAcceptanceEnv(root, filepath.Join(root, "regular"), mode); err == nil {
			t.Fatalf("regular file accepted as a socket: %+v", cfg)
		}
	}

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: endpoint, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	// The enclosing test fixture owns disk cleanup through the Recycle Bin.
	listener.SetUnlinkOnClose(false)
	defer listener.Close()
	if cfg, err := ValidateAcceptanceEnv(root, endpoint, BeforeSpawn); err == nil {
		t.Fatalf("pre-spawn accepted an existing socket: %+v", cfg)
	}
	if cfg, err := ValidateAcceptanceEnv(root, endpoint, AfterPluginInit); err != nil ||
		!strings.EqualFold(cfg.Endpoint, endpoint) {
		t.Fatalf("post-init rejected real socket: %+v, %v", cfg, err)
	}
	if cfg, err := ValidateAcceptanceEnv(root, "", AfterPluginInit); err == nil {
		t.Fatalf("post-init tolerated an unrelated socket in the tree: %+v", cfg)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if cfg, err := ValidateAcceptanceEnv(root, endpoint, AfterPluginInit); err == nil {
		t.Fatalf("post-init tolerated an inactive AF_UNIX endpoint: %+v", cfg)
	}
}

func TestValidateRootRejectsLinkedEntriesWithoutFollowingThem(t *testing.T) {
	fixture := testutil.RecycledTempDir(t)
	outside := filepath.Join(fixture, "ordinary-file")
	if err := os.WriteFile(outside, []byte("witness"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []struct {
		name string
		link func(string, string) error
	}{{"hardlink", os.Link}, {"symlink", os.Symlink}} {
		t.Run(kind.name, func(t *testing.T) {
			root := filepath.Join(fixture, kind.name)
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			if err := kind.link(outside, filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
			if cfg, err := ValidateAcceptanceEnv(root, "", BeforeSpawn); err == nil {
				t.Fatalf("hostile root tree accepted: %+v", cfg)
			}
		})
	}
}

func TestDOSVolumeTargetDoesNotTreatAliasesAsLocalVolumes(t *testing.T) {
	for target, want := range map[string]bool{
		"\\Device\\HarddiskVolume3":            true,
		"\\Device\\HarddiskVolume":             false,
		"\\Device\\HarddiskVolumes":            false,
		"\\Device\\HarddiskVolume3\\somewhere": false,
		"\\??\\C:\\synthetic-alias":            false,
		"\\Device\\Mup\\network-share":         false,
	} {
		if got := isLocalVolumeTarget(target); got != want {
			t.Errorf("device target %q classified local=%v, want %v", target, got, want)
		}
	}
}

func TestValidateRejectsVolumeRootBeforeVolumeLookup(t *testing.T) {
	for _, root := range []string{`C:\`, `Z:\`} {
		if cfg, err := ValidateAcceptanceEnv(root, "", BeforeSpawn); err == nil ||
			!strings.Contains(err.Error(), "volume root") {
			t.Fatalf("want lexical volume root rejection, got %+v, %v", cfg, err)
		}
	}
}

func TestValidateRejectsUnbindableSocketName(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	for _, name := range []string{"bad*name.sock", "bad?name.sock", "bad\"name.sock", strings.Repeat("a", 110) + ".sock"} {
		if cfg, err := ValidateAcceptanceEnv(root, filepath.Join(root, name), BeforeSpawn); err == nil {
			t.Fatalf("unusable socket name passed pre-spawn validation: %+v", cfg)
		}
	}
}
