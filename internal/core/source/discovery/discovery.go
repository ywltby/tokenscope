// Package discovery resolves the fixed source candidates for one collection.
package discovery

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

var orderedApps = [...]model.AgentKind{
	model.ClaudeCode, model.Codex, model.WorkBuddy, model.WorkBuddyAI, model.AntigravityCLI, model.AntigravityIDE, model.CodeBuddyCLI, model.ZCode, model.DeepSeekHarness, model.MiMo, model.Qoder, model.QoderCN, model.OpenCode,
}

type ProbeState uint8

const (
	Ready ProbeState = iota
	Missing
	NoPermission
	NotADirectory
	NotAFile
)

type RootProbe struct {
	State     ProbeState
	Canonical string
	Detail    string
}

type StartupEnv struct {
	OpenCodeDB                       string
	MiMoHome, MiMoDB, XDGDataHome    string
	DSHHome                          string
	ZCodeDBPath, ZCodeDB             string
	ZCodeDBPathSet, ZCodeDBSet       bool
	CodexHome, ClaudeConfigDir       string
	CodexHomeSet, ClaudeConfigDirSet bool
	CodeBuddyConfigDir               string
	CodeBuddyConfigDirSet            bool
	AcceptanceIsolated               bool
}

// CaptureStartupEnv is called once when constructing the production context,
// not while resolving a new collection. Empty and unset have different diagnoses.
func CaptureStartupEnv() StartupEnv {
	codex, codexSet := os.LookupEnv("CODEX_HOME")
	claude, claudeSet := os.LookupEnv("CLAUDE_CONFIG_DIR")
	codebuddy, codebuddySet := os.LookupEnv("CODEBUDDY_CONFIG_DIR")
	path, pathSet := os.LookupEnv("ZCODE_SESSION_DB_PATH")
	legacy, legacySet := os.LookupEnv("ZCODE_SESSION_DB")
	return StartupEnv{OpenCodeDB: os.Getenv("OPENCODE_DB"), MiMoHome: os.Getenv("MIMOCODE_HOME"), MiMoDB: os.Getenv("MIMOCODE_DB"), XDGDataHome: os.Getenv("XDG_DATA_HOME"), DSHHome: os.Getenv("DSH_HOME"), CodexHome: codex, CodexHomeSet: codexSet, ClaudeConfigDir: claude, ClaudeConfigDirSet: claudeSet,
		CodeBuddyConfigDir: codebuddy, CodeBuddyConfigDirSet: codebuddySet,
		ZCodeDBPath: path, ZCodeDBPathSet: pathSet, ZCodeDB: legacy, ZCodeDBSet: legacySet}
}

type Context struct {
	Home           string
	DataDir        string
	DefaultRoots   map[model.AgentKind][]string
	ClaudeMapping  string
	Env            StartupEnv
	AcceptanceRoot string
	Probe          func(path string) RootProbe
}

// ContextForHome computes only fixed candidates, without enumerating home.
func ContextForHome(home string, env StartupEnv) Context {
	return Context{
		Home: home, Env: env, ClaudeMapping: filepath.Join(home, ".claude.json"),
		DefaultRoots: map[model.AgentKind][]string{
			model.ClaudeCode:      {filepath.Join(home, ".claude", "projects")},
			model.Codex:           {filepath.Join(home, ".codex", "sessions"), filepath.Join(home, ".codex", "archived_sessions")},
			model.WorkBuddy:       {filepath.Join(home, ".workbuddy", "projects")},
			model.WorkBuddyAI:     {filepath.Join(home, ".workbuddy-ai", "projects")},
			model.AntigravityCLI:  {filepath.Join(home, ".gemini", "antigravity-cli")},
			model.AntigravityIDE:  {filepath.Join(home, ".gemini", "antigravity")},
			model.CodeBuddyCLI:    {filepath.Join(home, ".codebuddy", "projects")},
			model.DeepSeekHarness: {filepath.Join(home, ".dsh", "sessions")},
			model.ZCode:           {zcodeDB(filepath.Join(home, ".zcode"))},
			model.MiMo:            {filepath.Join(home, ".local", "share", "mimocode", "mimocode.db")},
			model.Qoder:           {filepath.Join(home, ".qoder", "projects")},
			model.QoderCN:         {filepath.Join(home, ".qoder-cn", "projects")},
			model.OpenCode:        {filepath.Join(home, ".local", "share", "opencode", "opencode.db")},
		},
	}
}

// ContextForAcceptance derives the same fixed fixture anchors as v0.11.0.
// An unavailable root remains isolated and never falls back to real defaults.
func ContextForAcceptance(root string, env StartupEnv) Context {
	env.AcceptanceIsolated = true
	source := func(parts ...string) string {
		return filepath.Join(append([]string{root, "sources"}, parts...)...)
	}
	return Context{
		AcceptanceRoot: root, Env: env, ClaudeMapping: source("claude", "claude.json"),
		DefaultRoots: map[model.AgentKind][]string{
			model.ClaudeCode:      {source("claude", "projects")},
			model.Codex:           {source("codex", "sessions"), source("codex", "archived_sessions")},
			model.WorkBuddy:       {source("workbuddy", "projects")},
			model.WorkBuddyAI:     {source("workbuddy-ai", "projects")},
			model.AntigravityCLI:  {source("antigravity-cli")},
			model.AntigravityIDE:  {source("antigravity-ide")},
			model.CodeBuddyCLI:    {source("codebuddy-cli", "projects")},
			model.DeepSeekHarness: {source("deepseek-harness", "sessions")},
			model.ZCode:           {zcodeDB(source("zcode"))},
			model.MiMo:            {source("mimocode", "mimocode.db")},
			model.Qoder:           {source("qoder", "projects")},
			model.QoderCN:         {source("qoder-cn", "projects")},
			model.OpenCode:        {source("opencode", "opencode.db")},
		},
	}
}

const nonDirectoryDetail = "路径存在但不是目录"

func FilesystemProbe(path string) RootProbe {
	link, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return RootProbe{State: Missing}
	case err != nil:
		return RootProbe{State: NoPermission, Detail: err.Error()}
	}
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if link.Mode()&os.ModeSymlink != 0 || link.Mode()&os.ModeIrregular != 0 {
			return RootProbe{State: NotADirectory, Detail: "失效链接（目标不存在）"}
		}
		return RootProbe{State: Missing}
	case err != nil:
		return RootProbe{State: NoPermission, Detail: err.Error()}
	case !info.IsDir():
		return RootProbe{State: NotADirectory, Detail: nonDirectoryDetail}
	}
	canonical, err := canonicalLedgerPath(path)
	if err != nil {
		return RootProbe{State: NoPermission, Detail: err.Error()}
	}
	return RootProbe{State: Ready, Canonical: unprefix(canonical)}
}

type OriginKind uint8

const (
	DefaultOrigin OriginKind = iota
	EnvOrigin
	ManualOrigin
)

type RootOrigin struct {
	Kind       OriginKind
	EnvVar     string
	ConfigPath string
	Enabled    bool
}

func (o RootOrigin) debugKind() string {
	switch o.Kind {
	case DefaultOrigin:
		return "Default"
	case EnvOrigin:
		return "Env(" + strconv.Quote(o.EnvVar) + ")"
	default:
		return "Manual"
	}
}

type ResolvedRoot struct {
	App                      model.AgentKind
	DisplayPath, IdentityKey string
	IdentityConfirmed        bool
	State                    ProbeState
	Detail                   string
	Origins                  []RootOrigin
	MappingPath              string
	Diagnostics              []string
	EffectiveEnabled         bool
	ConflictWith             string
}

// DiscoveryPath uses canonical spelling only when the filesystem verified it.
func (r ResolvedRoot) DiscoveryPath() string {
	if r.IdentityConfirmed {
		return r.IdentityKey
	}
	return r.DisplayPath
}

func (r ResolvedRoot) HiddenByDefaultMissing() bool {
	if r.State != Missing {
		return false
	}
	for _, origin := range r.Origins {
		if origin.Kind != DefaultOrigin {
			return false
		}
	}
	return true
}

func (r ResolvedRoot) SelectedForCollection() bool {
	if !r.EffectiveEnabled || r.ConflictWith != "" {
		return false
	}
	if isDatabase(r.App) {
		return r.State == Ready
	}
	for _, origin := range r.Origins {
		if origin.Kind == ManualOrigin && origin.Enabled {
			return true
		}
	}
	return r.State != Missing && r.State != NotADirectory
}

type ResolvedSources struct {
	MiMoIgnoredEnv            []string
	OpenCodeIgnoredEnv        []string
	Roots                     []ResolvedRoot
	Signature                 string
	CodeBuddyIgnoredEnv       string
	DeepSeekHarnessIgnoredEnv string
	ZCodeIgnoredEnv           string
	ZCodeEnvPreference        bool
}

type sourceCandidate struct {
	app             model.AgentKind
	displayPath     string
	probe           RootProbe
	origin          RootOrigin
	mapping         string
	mappingDisabled bool
	diagnostics     []string
}

type resolver struct {
	miMoIgnoredEnv     []string
	openCodeIgnoredEnv []string
	ctx                Context
	scope              *acceptanceScope
	isolated           bool
	zcodeEnabled       bool
	mimoEnabled        bool
	openCodeEnabled    bool
	dshEnabled         bool
	candidates         []sourceCandidate
}

func Resolve(ctx Context, configured settings.Settings) ResolvedSources {
	r := resolver{
		ctx:             ctx,
		isolated:        ctx.Env.AcceptanceIsolated || ctx.AcceptanceRoot != "",
		mimoEnabled:     configured.SourceConfig(model.MiMo).Enabled,
		openCodeEnabled: configured.SourceConfig(model.OpenCode).Enabled,
		zcodeEnabled:    configured.SourceConfig(model.ZCode).Enabled,
		dshEnabled:      configured.SourceConfig(model.DeepSeekHarness).Enabled,
	}
	if r.isolated {
		r.scope, _ = newAcceptanceScope(ctx.AcceptanceRoot)
	}
	if r.ctx.DefaultRoots == nil && ctx.Home != "" {
		defaults := ContextForHome(ctx.Home, ctx.Env)
		r.ctx.DefaultRoots = defaults.DefaultRoots
		if r.ctx.ClaudeMapping == "" {
			r.ctx.ClaudeMapping = defaults.ClaudeMapping
		}
	}

	var codeBuddyIgnoredEnv, dshIgnoredEnv string
	for _, app := range orderedApps {
		cfg := configured.SourceConfig(app)
		defaults := r.ctx.DefaultRoots[app]
		if app == model.AntigravityIDE && !cfg.Enabled {
			// The legacy IDE source is explicitly authorized: a disabled
			// source must not probe its directory, even to report status.
			continue
		}
		if cfg.LegacyFormat && (app == model.ClaudeCode || app == model.Codex) {
			r.addLegacy(app, cfg, defaults)
			continue
		}
		if app == model.MiMo || app == model.OpenCode {
			r.addChannelDatabases(app, cfg, defaults)
			continue
		}
		var defaultDiagnostics []string
		if app == model.ZCode && r.ctx.Env.ZCodeDBPathSet && r.ctx.Env.ZCodeDBSet && r.ctx.Env.ZCodeDB != r.ctx.Env.ZCodeDBPath {
			defaultDiagnostics = append(defaultDiagnostics, "ZCODE_SESSION_DB_PATH 优先于兼容名 ZCODE_SESSION_DB")
		}
		if env, path, set := r.appEnvironment(app); set {
			base, diag := environmentCandidate(path)
			if app == model.DeepSeekHarness && !r.isolated && cfg.Enabled && cfg.AutoDiscover && len(diag) > 0 {
				dshIgnoredEnv = env
			}
			if app == model.CodeBuddyCLI && !r.isolated && cfg.Enabled && cfg.AutoDiscover && len(diag) != 0 {
				codeBuddyIgnoredEnv = env
			}
			defaultDiagnostics = append(defaultDiagnostics, diag...)
			switch {
			case r.isolated:
				defaultDiagnostics = append(defaultDiagnostics, "验收隔离模式：环境变量 "+env+" 已忽略（不把隔离根之外的目录当作来源）")
			case base == "" && len(diag) == 0:
				defaultDiagnostics = append(defaultDiagnostics, "环境变量 "+env+" 为空串，已忽略")
			case base != "":
				for _, p := range envPaths(app, base) {
					r.add(app, RootOrigin{Kind: EnvOrigin, EnvVar: env, ConfigPath: p,
						Enabled: r.autoEnabled(app, cfg, p)}, "", true, nil, true)
				}
			}
		}
		for _, p := range defaults {
			var mapping string
			if app == model.ClaudeCode {
				mapping = r.ctx.ClaudeMapping
			}
			r.add(app, RootOrigin{Kind: DefaultOrigin, ConfigPath: p, Enabled: r.autoEnabled(app, cfg, p)},
				mapping, false, defaultDiagnostics, true)
		}
		for _, entry := range cfg.AdditionalPaths {
			if !r.add(app, RootOrigin{Kind: ManualOrigin, ConfigPath: entry.Path, Enabled: entry.Enabled}, "", true, nil, false) {
				r.attachToDefaults(app, isolationDiagnostic(entry.Path, false))
			}
		}
	}
	rows := r.merge()
	// The original context signature describes candidates before applying the
	// app-wide switch or resolving ownership conflicts.
	signature := contextSignature(rows)
	for i := range rows {
		rows[i].EffectiveEnabled = rows[i].EffectiveEnabled && configured.SourceConfig(rows[i].App).Enabled
	}
	markOwnership(rows)
	result := ResolvedSources{MiMoIgnoredEnv: r.miMoIgnoredEnv, OpenCodeIgnoredEnv: r.openCodeIgnoredEnv, Roots: rows, Signature: signature, CodeBuddyIgnoredEnv: codeBuddyIgnoredEnv, DeepSeekHarnessIgnoredEnv: dshIgnoredEnv}
	if !r.isolated && configured.SourceConfig(model.ZCode).AutoDiscover {
		name, value, set := r.appEnvironment(model.ZCode)
		if set && !validDBPath(strings.TrimSpace(value)) {
			result.ZCodeIgnoredEnv = name
		}
		env := r.ctx.Env
		result.ZCodeEnvPreference = (env.ZCodeDBPathSet || env.ZCodeDBPath != "") &&
			(env.ZCodeDBSet || env.ZCodeDB != "") && env.ZCodeDBPath != env.ZCodeDB
	}
	return result
}

// Database sources check each file separately. Disabled DeepSeek Harness roots
// stay visible as configured paths without probing or resolving aliases.
func (r resolver) usesDirectoryProbe(app model.AgentKind) bool {
	return !isDatabase(app) && (app != model.DeepSeekHarness || r.dshEnabled)
}

func (r resolver) autoEnabled(app model.AgentKind, cfg settings.SourceConfig, path string) bool {
	if !cfg.AutoDiscover {
		return false
	}
	if r.usesDirectoryProbe(app) {
		return !r.excluded(cfg, path)
	}
	for _, excluded := range cfg.ExcludedAutoPaths {
		if strings.EqualFold(filepath.Clean(path), filepath.Clean(excluded)) {
			return false
		}
	}
	return true
}

func (r resolver) appEnvironment(app model.AgentKind) (name, value string, set bool) {
	switch app {
	case model.DeepSeekHarness:
		if r.isolated {
			return "", "", false
		}
		value = fsutil.DSHHome(r.ctx.Home, r.ctx.Env.DSHHome)
		return "DSH_HOME", value, value != ""
	case model.ZCode:
		if r.ctx.Env.ZCodeDBPathSet || r.ctx.Env.ZCodeDBPath != "" {
			return "ZCODE_SESSION_DB_PATH", r.ctx.Env.ZCodeDBPath, true
		}
		return "ZCODE_SESSION_DB", r.ctx.Env.ZCodeDB, r.ctx.Env.ZCodeDBSet || r.ctx.Env.ZCodeDB != ""
	case model.ClaudeCode:
		value = r.ctx.Env.ClaudeConfigDir
		return "CLAUDE_CONFIG_DIR", value, r.ctx.Env.ClaudeConfigDirSet || value != ""
	case model.Codex:
		value = r.ctx.Env.CodexHome
		return "CODEX_HOME", value, r.ctx.Env.CodexHomeSet || value != ""
	case model.CodeBuddyCLI:
		value = r.ctx.Env.CodeBuddyConfigDir
		return "CODEBUDDY_CONFIG_DIR", value, r.ctx.Env.CodeBuddyConfigDirSet || value != ""
	default:
		return "", "", false
	}
}

func environmentCandidate(raw string) (string, []string) {
	base := strings.TrimSpace(raw)
	if base != "" && !filepath.IsAbs(base) {
		return "", []string{fmt.Sprintf("环境变量指向相对路径 %q，已忽略（环境变量必须是绝对路径；修改后需重启）", base)}
	}
	return base, nil
}

func envPaths(app model.AgentKind, home string) []string {
	if app == model.ZCode {
		return []string{home}
	}
	if app == model.DeepSeekHarness {
		return []string{filepath.Join(home, "sessions")}
	}
	if app == model.Codex {
		return []string{filepath.Join(home, "sessions"), filepath.Join(home, "archived_sessions")}
	}
	return []string{filepath.Join(home, "projects")}
}

func (r *resolver) addLegacy(app model.AgentKind, cfg settings.SourceConfig, defaults []string) {
	diag := []string{"旧格式配置尚未迁移：仍按 v1 语义解析根"}
	configured := ""
	if cfg.Dir != nil && strings.TrimSpace(*cfg.Dir) != "" {
		configured = *cfg.Dir
	}
	dropped := false
	if configured != "" {
		_, allowed := r.allowed(configured)
		dropped = !allowed
		if dropped {
			diag = append(diag, isolationDiagnostic(configured, false))
		}
	}
	origin := RootOrigin{Enabled: true}
	paths := defaults
	switch {
	case configured != "" && !dropped:
		paths = []string{configured}
	case app == model.Codex && r.isolated:
		diag = append(diag, "验收隔离模式：环境变量 CODEX_HOME 已忽略（不把隔离根之外的目录当作来源）")
	case app == model.Codex:
		_, value, _ := r.appEnvironment(app)
		if base, _ := environmentCandidate(value); base != "" {
			origin.Kind, origin.EnvVar = EnvOrigin, "CODEX_HOME"
			paths = envPaths(app, base)
		}
	}
	disableMapping := app == model.ClaudeCode && cfg.Dir != nil && !dropped
	mapping := ""
	if app == model.ClaudeCode && !disableMapping {
		mapping = r.ctx.ClaudeMapping
	}
	for _, p := range paths {
		origin.ConfigPath = p
		r.add(app, origin, mapping, disableMapping, diag, true)
	}
}

func (r resolver) allowed(path string) (string, bool) {
	if !r.isolated {
		return path, true
	}
	if r.scope == nil {
		return "", false
	}
	resolved, err := r.scope.resolve(path)
	return resolved, err == nil
}

func (r resolver) probe(path string) RootProbe {
	if r.ctx.Probe != nil {
		return r.ctx.Probe(path)
	}
	if !r.isolated {
		return FilesystemProbe(path)
	}
	// No unanchored Stat or canonicalize call is needed after the scoped
	// pathname proof. The default acceptance probe keeps using that scope.
	entry, err := r.scope.entry(path, false)
	if errors.Is(err, fs.ErrNotExist) {
		return RootProbe{State: Missing}
	}
	if err != nil {
		return RootProbe{State: NoPermission, Detail: err.Error()}
	}
	if !entry.dir {
		return RootProbe{State: NotADirectory, Detail: nonDirectoryDetail}
	}
	return RootProbe{State: Ready, Canonical: entry.path}
}

func isolationDiagnostic(path string, placeholder bool) string {
	action := "已忽略"
	if placeholder {
		action = "已停用"
	}
	return fmt.Sprintf("验收隔离模式：路径 %s 的真实位置不在验收根内（含 .. 别名/链接别名/无法解析），%s——不把隔离根之外的目录当作来源", path, action)
}

func (r *resolver) add(app model.AgentKind, origin RootOrigin, mapping string, mappingDisabled bool, diagnostics []string, keepPlaceholder bool) bool {
	display := origin.ConfigPath
	if app == model.ZCode && origin.Kind == ManualOrigin && validDBPath(display) {
		display = zcodeDB(display)
	}
	probeDir := r.usesDirectoryProbe(app)
	path, allowed := display, true
	if probeDir {
		path, allowed = r.allowed(display)
	} else if r.isolated {
		allowed = false
		if r.scope != nil && (!isDatabase(app) || validDBPath(display)) {
			_, err := r.scope.relativeParts(filepath.Clean(display))
			allowed = err == nil
		}
	}
	info := RootProbe{State: Missing}
	diag := append([]string(nil), diagnostics...)
	if allowed {
		if isDatabase(app) {
			if r.ctx.BlocksDatabasePath(path) {
				info = RootProbe{State: NoPermission, Detail: "来源必须是独立的本地数据库文件"}
			} else if !origin.Enabled || app == model.ZCode && !r.zcodeEnabled || app == model.MiMo && !r.mimoEnabled || app == model.OpenCode && !r.openCodeEnabled {
				info = RootProbe{State: Missing}
			} else if r.ctx.Probe != nil {
				info = r.ctx.Probe(path)
			} else {
				info = ProbeDatabaseFile(path, r.ctx.AcceptanceRoot)
				// A manual path may be a directory or any named file. Only
				// descend into a verified directory, never a link.
				if (app == model.MiMo || app == model.OpenCode) && origin.Kind == ManualOrigin && info.State == NotAFile {
					if _, release, err := openAcceptanceRoot(path); err == nil {
						defer release()
						display = filepath.Join(path, databaseName(app))
						path = display
						if !r.ctx.BlocksDatabasePath(path) {
							info = ProbeDatabaseFile(path, r.ctx.AcceptanceRoot)
						}
					}
				}
			}
			if info.Detail != "" {
				diag = append(diag, info.Detail)
			}
		} else if probeDir {
			info = r.probe(path)
		}
		if r.isolated && info.Canonical != "" {
			// Only independently checked physical paths are trusted here.
			info.Canonical = path
		}
	} else if !keepPlaceholder {
		return false
	} else {
		origin.Enabled = false
		diag = append(diag, isolationDiagnostic(origin.ConfigPath, true))
	}
	r.candidates = append(r.candidates, sourceCandidate{app: app, displayPath: display, probe: info, origin: origin, mapping: mapping, mappingDisabled: mappingDisabled, diagnostics: diag})
	return true
}

func (r *resolver) attachToDefaults(app model.AgentKind, diagnostic string) {
	for i := range r.candidates {
		c := &r.candidates[i]
		if c.app == app && c.origin.Kind == DefaultOrigin {
			c.diagnostics = append(c.diagnostics, diagnostic)
		}
	}
}

func (r resolver) comparisonKey(path string) string {
	if r.isolated {
		if resolved, ok := r.allowed(path); ok {
			return lexicalKey(resolved)
		}
		return lexicalKey(path)
	}
	if resolved, err := canonicalLedgerPath(path); err == nil {
		path = resolved
	}
	return lexicalKey(path)
}

func lexicalKey(path string) string {
	path = unprefix(path)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	} else {
		path = filepath.Clean(path)
	}
	return strings.ToLower(path)
}

func unprefix(path string) string {
	if rest, ok := strings.CutPrefix(path, "\\\\?\\UNC\\"); ok {
		return "\\\\" + rest
	}
	if rest, ok := strings.CutPrefix(path, "\\\\?\\"); ok {
		return rest
	}
	return path
}

func (r resolver) excluded(cfg settings.SourceConfig, path string) bool {
	if len(cfg.ExcludedAutoPaths) == 0 {
		return false
	}
	key := r.comparisonKey(path)
	for _, p := range cfg.ExcludedAutoPaths {
		if r.comparisonKey(p) == key {
			return true
		}
	}
	return false
}

func (r resolver) merge() []ResolvedRoot {
	type identity struct {
		app model.AgentKind
		key string
	}
	var rows []ResolvedRoot
	var mappingDisabled []bool
	positions := make(map[identity]int)
	for _, c := range r.candidates {
		key := c.probe.Canonical
		if key != "" {
			key = unprefix(key)
		} else if isDatabase(c.app) {
			key = filepath.Clean(c.displayPath)
		} else if !r.usesDirectoryProbe(c.app) {
			key = lexicalKey(c.displayPath)
		} else {
			key = r.comparisonKey(c.origin.ConfigPath)
		}
		k := identity{c.app, key}
		if isDatabase(c.app) {
			k.key = strings.ToLower(key)
		}
		if i, ok := positions[k]; ok {
			row := &rows[i]
			row.Origins = append(row.Origins, c.origin)
			row.Diagnostics = append(row.Diagnostics, c.diagnostics...)
			if row.MappingPath == "" {
				row.MappingPath = c.mapping
			}
			mappingDisabled[i] = mappingDisabled[i] || c.mappingDisabled
			if isDatabase(c.app) && c.probe.State == Ready && row.State != Ready {
				row.State, row.Detail, row.IdentityConfirmed = Ready, c.probe.Detail, true
			}
			if row.State != c.probe.State || row.Detail != c.probe.Detail {
				row.Diagnostics = append(row.Diagnostics, fmt.Sprintf("同一根在不同候选下探测状态不同：%s / %s", stateDebug(row.State, row.Detail), stateDebug(c.probe.State, c.probe.Detail)))
			}
			continue
		}
		positions[k] = len(rows)
		rows = append(rows, ResolvedRoot{App: c.app, DisplayPath: c.displayPath, IdentityKey: key, IdentityConfirmed: c.probe.Canonical != "",
			State: c.probe.State, Detail: c.probe.Detail, Origins: []RootOrigin{c.origin}, MappingPath: c.mapping, Diagnostics: c.diagnostics})
		mappingDisabled = append(mappingDisabled, c.mappingDisabled)
	}
	for i := range rows {
		row := &rows[i]
		sort.SliceStable(row.Origins, func(a, b int) bool {
			l, r := row.Origins[a], row.Origins[b]
			if l.Kind != r.Kind {
				return l.Kind < r.Kind
			}
			return l.ConfigPath < r.ConfigPath
		})
		hasClaudeEnv := false
		for _, origin := range row.Origins {
			row.EffectiveEnabled = row.EffectiveEnabled || origin.Enabled
			hasClaudeEnv = hasClaudeEnv || origin.EnvVar == "CLAUDE_CONFIG_DIR"
		}
		if !row.IdentityConfirmed {
			row.Diagnostics = append(row.Diagnostics, "身份未确认：目录不可访问，仅按逻辑路径比较")
		}
		if row.App != model.ClaudeCode {
			continue
		}
		switch {
		case row.MappingPath != "" && len(row.Origins) > 1:
			row.Diagnostics = append(row.Diagnostics, "同一物理根由多个候选指到：项目映射采用已核实的默认绑定")
		case row.MappingPath != "":
		case mappingDisabled[i] && hasClaudeEnv:
			row.Diagnostics = append(row.Diagnostics, "CLAUDE_CONFIG_DIR 根的项目映射位置未核实，已禁用映射（不借用默认映射）")
		case mappingDisabled[i]:
			row.Diagnostics = append(row.Diagnostics, "该根为手动追加目录，项目映射已禁用（沿用 A03）")
		default:
			row.Diagnostics = append(row.Diagnostics, "项目映射绑定未指定，已禁用")
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].App != rows[j].App {
			return rows[i].App < rows[j].App
		}
		return rows[i].IdentityKey < rows[j].IdentityKey
	})
	return rows
}

func stateDebug(state ProbeState, detail string) string {
	switch state {
	case Ready:
		return "Ready"
	case Missing:
		return "Missing"
	case NoPermission:
		return "NoPermission(" + strconv.Quote(detail) + ")"
	case NotADirectory:
		return "NotADirectory(" + strconv.Quote(detail) + ")"
	case NotAFile:
		return "NotAFile(" + strconv.Quote(detail) + ")"
	default:
		return "Missing"
	}
}

func contextSignature(rows []ResolvedRoot) string {
	hash := fnv.New64a()
	for _, row := range rows {
		fmt.Fprintf(hash, "%s|%s|%t|%s|map=%s|origins=", row.App, row.IdentityKey, row.EffectiveEnabled, stateDebug(row.State, row.Detail), row.MappingPath)
		for i, o := range row.Origins {
			if i != 0 {
				fmt.Fprint(hash, ",")
			}
			fmt.Fprintf(hash, "%s=%s=%t", o.debugKind(), o.ConfigPath, o.Enabled)
		}
		fmt.Fprint(hash, ";")
	}
	return fmt.Sprintf("%016x", hash.Sum64())
}

func rootsNest(a, b string) bool {
	a = strings.TrimRight(a, "/\\")
	b = strings.TrimRight(b, "/\\")
	if a == "" || b == "" {
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	if a == b {
		return true
	}
	return strings.HasPrefix(b, a) && (b[len(a)] == '/' || b[len(a)] == '\\')
}

func markOwnership(rows []ResolvedRoot) {
	keys := make([]string, len(rows))
	for i := range rows {
		keys[i] = lexicalKey(rows[i].IdentityKey)
	}
	for i := range rows {
		if !rows[i].EffectiveEnabled || isDatabase(rows[i].App) && rows[i].State != Ready {
			continue
		}
		for j := i + 1; j < len(rows); j++ {
			if !rows[j].EffectiveEnabled || isDatabase(rows[j].App) && rows[j].State != Ready || rows[i].App == rows[j].App || !rootsNest(keys[i], keys[j]) {
				continue
			}
			for _, pair := range [][2]int{{i, j}, {j, i}} {
				row, peer := &rows[pair[0]], &rows[pair[1]]
				if row.ConflictWith == "" {
					row.ConflictWith = peer.DisplayPath
				}
				addDiagnostic(row, fmt.Sprintf("与 %s 的 %s 冲突（相同或互为父子）：本轮双方都不读取", peer.App, peer.DisplayPath))
			}
		}
	}
	for i := range rows {
		if !rows[i].EffectiveEnabled {
			continue
		}
		for j := range rows {
			if rows[i].App != rows[j].App || !rows[j].EffectiveEnabled || len(keys[i]) <= len(keys[j]) || !rootsNest(keys[i], keys[j]) {
				continue
			}
			parent := rows[j].DisplayPath
			addDiagnostic(&rows[i], fmt.Sprintf("与 %s 重叠，文件由 %s 读取", parent, parent))
		}
	}
}

// MarkDatabaseOwnership applies the normal cross-app ownership rules to
// explicit source plans whose database candidates were probed.
func MarkDatabaseOwnership(rows []ResolvedRoot) {
	for _, row := range rows {
		if isDatabase(row.App) && row.SelectedForCollection() {
			markOwnership(rows)
			return
		}
	}
}

func addDiagnostic(row *ResolvedRoot, message string) {
	for _, d := range row.Diagnostics {
		if d == message {
			return
		}
	}
	row.Diagnostics = append(row.Diagnostics, message)
}
