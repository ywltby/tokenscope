// Package acceptance validates the isolated inputs of acceptance builds.
package acceptance

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
)

const maxSocketPathBytes = len(syscall.RawSockaddrUnix{}.Path) - 1

type Mode uint8

const (
	// BeforeSpawn is used by the driver before any plugin can bind.
	BeforeSpawn Mode = iota
	// AfterPluginInit is used by main after the unmodified plugin's init.
	AfterPluginInit
)

type Config struct {
	Root      string
	Endpoint  string
	validated validatedPaths
}

// ValidateAcceptanceEnv validates the root and optional Unix socket pathname.
// Neither validation phase creates a socket, fixture, or application file.
func ValidateAcceptanceEnv(root, endpoint string, mode Mode) (Config, error) {
	if mode != BeforeSpawn && mode != AfterPluginInit {
		return Config{}, errors.New("invalid acceptance validation mode")
	}
	root, err := cleanPath(root)
	if err != nil {
		return Config{}, fmt.Errorf("TOKENSCOPE_ACCEPTANCE_ROOT: %w", err)
	}
	if root == filepath.Dir(root) {
		return Config{}, errors.New("the acceptance root cannot be a volume root")
	}
	rootIdentity, err := volumeIdentity(root)
	if err != nil {
		return Config{}, fmt.Errorf("acceptance root volume: %w", err)
	}
	locations, err := loadProtectedLocations()
	if err != nil {
		return Config{}, err
	}
	if denied(rootIdentity, locations) {
		return Config{}, errors.New("acceptance root overlaps a protected path")
	}

	if endpoint != "" {
		endpoint, err = cleanPath(endpoint)
		if err != nil {
			return Config{}, fmt.Errorf("MYGO_AUTOMATION: %w", err)
		}
		if err := checkSocketPathLength(endpoint); err != nil {
			return Config{}, err
		}
		if _, err := volumeIdentity(endpoint); err != nil {
			return Config{}, fmt.Errorf("automation endpoint volume: %w", err)
		}
		// Check the lexical scope before any target path is inspected.
		if !contains(root, filepath.Dir(endpoint), runtime.GOOS == "windows") {
			return Config{}, errors.New("automation endpoint is outside the acceptance root")
		}
	}

	root, err = realDirectory(root)
	if err != nil {
		return Config{}, fmt.Errorf("acceptance root: %w", err)
	}
	rootIdentity, err = volumeIdentity(root)
	if err != nil {
		return Config{}, err
	}
	if denied(rootIdentity, locations) {
		return Config{}, errors.New("canonical acceptance root overlaps a protected path")
	}

	if endpoint != "" {
		parent, err := realDirectory(filepath.Dir(endpoint))
		if err != nil {
			return Config{}, fmt.Errorf("automation endpoint parent: %w", err)
		}
		if !contains(root, parent, false) {
			return Config{}, errors.New("automation endpoint parent resolves outside the acceptance root")
		}
		endpoint = filepath.Join(parent, filepath.Base(endpoint))
		if endpoint, err = checkEndpoint(endpoint, mode); err != nil {
			return Config{}, err
		}
	}
	if err := scanRoot(root, endpoint, mode); err != nil {
		return Config{}, fmt.Errorf("inspect acceptance root: %w", err)
	}
	if endpoint != "" && mode == AfterPluginInit {
		// A real AF_UNIX tag can also remain after a crash. Require a
		// listener, with a bounded connect and no request.
		conn, err := net.DialTimeout("unix", endpoint, 250*time.Millisecond)
		if err != nil {
			return Config{}, fmt.Errorf("automation endpoint is not listening: %w", err)
		}
		if err := conn.Close(); err != nil {
			return Config{}, err
		}
	}
	return Config{Root: root, Endpoint: endpoint, validated: validatedPaths{root, endpoint}}, nil
}

func checkSocketPathLength(endpoint string) error {
	if len(endpoint) > maxSocketPathBytes {
		return fmt.Errorf("automation endpoint exceeds the AF_UNIX pathname limit of %d bytes", maxSocketPathBytes)
	}
	return nil
}

func checkEndpoint(endpoint string, mode Mode) (string, error) {
	if err := checkSocketPathLength(endpoint); err != nil {
		return "", err
	}
	info, err := os.Lstat(endpoint)
	if mode == BeforeSpawn {
		if errors.Is(err, fs.ErrNotExist) {
			return endpoint, nil
		}
		if err == nil {
			return "", errors.New("automation endpoint already exists")
		}
		return "", fmt.Errorf("inspect automation endpoint: %w", err)
	}
	if err != nil {
		return "", fmt.Errorf("inspect bound automation endpoint: %w", err)
	}
	if !boundSocket(info) {
		return "", errors.New("automation endpoint is not an AF_UNIX socket")
	}
	canonical, err := filepath.EvalSymlinks(endpoint)
	if err != nil {
		return "", fmt.Errorf("resolve bound automation endpoint: %w", err)
	}
	if filepath.Dir(canonical) != filepath.Dir(endpoint) {
		return "", errors.New("bound automation endpoint changed its parent")
	}
	return canonical, nil
}

func scanRoot(root, endpoint string, mode Mode) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if mode == AfterPluginInit && path == endpoint && boundSocket(info) {
			return nil
		}
		if reparsePoint(info) {
			return fmt.Errorf("reparse point in acceptance root: %s", path)
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("non-regular file in acceptance root: %s", path)
		}
		if err := requireSingleLink(path, info); err != nil {
			return err
		}
		return nil
	})
}

type protectedLocations struct {
	homes         []string
	codeBuddyRoot string
	dshRoots      []string
	channelRoots  []string
}

func loadProtectedLocations() (protectedLocations, error) {
	home, err := authoritativeHome()
	if err != nil {
		return protectedLocations{}, fmt.Errorf("locate protected profile: %w", err)
	}
	home, err = cleanPath(home)
	if err != nil {
		return protectedLocations{}, fmt.Errorf("protected profile: %w", err)
	}
	identity, err := volumeIdentity(home)
	if err != nil {
		return protectedLocations{}, fmt.Errorf("protected profile volume: %w", err)
	}
	homes := []string{identity}
	profiles := []string{home}
	// An injected profile makes synthetic tests useful, but can only add
	// denials. The operating system's profile is always checked as well.
	if override, err := cleanPath(os.Getenv("USERPROFILE")); err == nil {
		if extra, err := volumeIdentity(override); err == nil && extra != identity {
			homes = append(homes, extra)
			profiles = append(profiles, override)
		}
	}
	locations := protectedLocations{homes: homes}
	for _, profile := range profiles {
		path := fsutil.DSHHome(profile, os.Getenv("DSH_HOME"))
		if !filepath.IsAbs(path) {
			continue
		}
		physical, err := protectedSourcePath(filepath.Clean(path))
		if err != nil {
			return protectedLocations{}, fmt.Errorf("resolve protected DeepSeek Harness path: %w", err)
		}
		id, err := volumeIdentity(physical)
		if err != nil {
			return protectedLocations{}, fmt.Errorf("protected DeepSeek Harness volume: %w", err)
		}
		locations.dshRoots = append(locations.dshRoots, id)
	}
	for _, entry := range []struct{ env, child string }{{"MIMOCODE_HOME", "data"}, {"XDG_DATA_HOME", "mimocode"}, {"XDG_DATA_HOME", "opencode"}} {
		base, err := cleanPath(strings.TrimSpace(os.Getenv(entry.env)))
		if err != nil {
			continue
		}
		physical, err := protectedSourcePath(filepath.Join(base, entry.child))
		if err != nil {
			return protectedLocations{}, fmt.Errorf("resolve protected channel database path: %w", err)
		}
		id, err := volumeIdentity(physical)
		if err != nil {
			return protectedLocations{}, fmt.Errorf("protected channel database volume: %w", err)
		}
		locations.channelRoots = append(locations.channelRoots, id)
	}
	if raw := strings.TrimSpace(os.Getenv("CODEBUDDY_CONFIG_DIR")); filepath.IsAbs(raw) {
		physical, err := protectedSourcePath(filepath.Clean(raw))
		if err != nil {
			return protectedLocations{}, fmt.Errorf("resolve protected CodeBuddy path: %w", err)
		}
		locations.codeBuddyRoot, err = volumeIdentity(physical)
		if err != nil {
			return protectedLocations{}, fmt.Errorf("protected CodeBuddy volume: %w", err)
		}
	}
	return locations, nil
}

// Resolve the longest existing prefix, so an absent directory below a junction
// is compared to the same physical spelling as the acceptance write target.
func protectedSourcePath(path string) (string, error) {
	current, suffix := path, ""
	for {
		canonical, err := fsutil.CanonicalPath(current)
		if err == nil {
			return filepath.Join(canonical, suffix), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || current == filepath.Dir(current) {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(current), suffix)
		current = filepath.Dir(current)
	}
}

func cleanPath(raw string) (string, error) {
	if !filepath.IsAbs(raw) || strings.IndexByte(raw, 0) >= 0 {
		return "", errors.New("an absolute local path is required")
	}
	clean := filepath.Clean(raw)
	if runtime.GOOS == "windows" {
		volume := filepath.VolumeName(clean)
		if len(volume) != 2 || volume[1] != ':' {
			return "", errors.New("device and network paths are not allowed")
		}
		for _, part := range strings.Split(clean[len(volume):], string(filepath.Separator)) {
			if part != "" && (!filepath.IsLocal(part) || strings.TrimRight(part, ". ") != part ||
				strings.ContainsAny(part, `<>"|?*`) || strings.ContainsFunc(part, func(c rune) bool { return c < 0x20 })) {
				return "", errors.New("unsafe Windows pathname component")
			}
		}
	}
	return clean, nil
}

func denied(root string, locations protectedLocations) bool {
	fold := runtime.GOOS == "windows"
	for _, path := range locations.channelRoots {
		if contains(root, path, fold) || contains(path, root, fold) {
			return true
		}
	}
	for _, path := range locations.dshRoots {
		if contains(root, path, fold) || contains(path, root, fold) {
			return true
		}
	}
	if extra := locations.codeBuddyRoot; extra != "" && (contains(root, extra, fold) || contains(extra, root, fold)) {
		return true
	}
	for _, key := range []string{"ZCODE_SESSION_DB_PATH", "ZCODE_SESSION_DB", "MIMOCODE_DB", "OPENCODE_DB"} {
		// Match discovery's trimming of the environment value, not the target path.
		path, err := cleanPath(strings.TrimSpace(os.Getenv(key)))
		if err != nil {
			continue
		}
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			if protected, err := volumeIdentity(path + suffix); err == nil && (contains(root, protected, fold) || contains(protected, root, fold)) {
				return true
			}
		}
	}
	for _, home := range locations.homes {
		if contains(root, home, fold) {
			return true
		}
		for _, relative := range []string{
			".tokenscope", ".claude", ".codex", ".cc-switch", ".workbuddy",
			".workbuddy-ai", ".codebuddy", ".zcode", ".dsh", ".qoder", ".qoder-cn",
			filepath.Join(".local", "share", "mimocode"), filepath.Join(".local", "share", "opencode"), filepath.Join(".gemini", "antigravity-cli"), filepath.Join(".gemini", "antigravity"),
		} {
			protected := home + string(filepath.Separator) + relative
			if contains(root, protected, fold) || contains(protected, root, fold) {
				return true
			}
		}
	}
	return false
}

func contains(parent, target string, fold bool) bool {
	if fold {
		parent, target = strings.ToUpper(parent), strings.ToUpper(target)
	}
	return parent == target || strings.HasPrefix(target, strings.TrimRight(parent, string(filepath.Separator))+string(filepath.Separator))
}

func realDirectory(path string) (string, error) {
	// Check ancestors before counting on Lstat: the last component may be
	// normal while an earlier junction redirects the whole subtree.
	var ancestors []string
	for current := path; ; current = filepath.Dir(current) {
		ancestors = append(ancestors, current)
		if filepath.Dir(current) == current {
			break
		}
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		info, err := os.Lstat(ancestors[i])
		if err != nil {
			return "", err
		}
		if !info.IsDir() || reparsePoint(info) {
			return "", fmt.Errorf("not an ordinary directory: %s", ancestors[i])
		}
	}
	return filepath.EvalSymlinks(path)
}
