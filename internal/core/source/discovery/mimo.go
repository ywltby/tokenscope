package discovery

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

func isDatabase(app model.AgentKind) bool {
	return app == model.ZCode || app == model.MiMo || app == model.OpenCode
}

var miMoChannel = regexp.MustCompile(`(?i)^mimocode-[a-z0-9][a-z0-9_-]*\.db$`)

var openCodeChannel = regexp.MustCompile(`(?i)^opencode-[a-z0-9][a-z0-9._-]*\.db$`)

func databaseName(app model.AgentKind) string {
	if app == model.OpenCode {
		return "opencode.db"
	}
	return "mimocode.db"
}

func (r *resolver) addChannelDatabases(app model.AgentKind, cfg settings.SourceConfig, defaults []string) {
	channel, label := miMoChannel, "MiMo"
	if app == model.OpenCode {
		channel, label = openCodeChannel, "OpenCode"
	}
	add := func(p, env string) {
		o := RootOrigin{ConfigPath: p, EnvVar: env, Enabled: r.autoEnabled(app, cfg, p)}
		if env != "" {
			o.Kind = EnvOrigin
		}
		r.add(app, o, "", true, nil, true)
	}
	// Only inspect fixed application data directories, never the parent of an
	// arbitrary DB override or a manually supplied path.
	directories := map[string][]string{}
	addRoot := func(db, env string) {
		add(db, env)
		if !cfg.Enabled || !cfg.AutoDiscover || r.ctx.Probe != nil || r.ctx.BlocksDatabasePath(db) || r.isolated && r.scope == nil || ValidateDatabasePath(db, r.ctx.AcceptanceRoot) != nil {
			return
		}
		dir := filepath.Dir(db)
		if strings.EqualFold(dir, r.ctx.Home) || dir == filepath.Dir(dir) {
			return
		}
		k := strings.ToLower(dir)
		names, ok := directories[k]
		if !ok {
			_, release, err := openAcceptanceRoot(dir)
			if err != nil {
				return
			}
			defer release()
			files, err := os.ReadDir(dir)
			if err != nil {
				r.attachToDefaults(app, "无法列出 "+label+" 通道库")
				return
			}
			for _, f := range files {
				if !f.IsDir() && channel.MatchString(f.Name()) {
					names = append(names, f.Name())
				}
			}
			directories[k] = names
		}
		for _, name := range names {
			add(filepath.Join(dir, name), env)
		}
	}
	base := ""
	for _, p := range defaults {
		if base == "" {
			base = filepath.Dir(p)
		}
		addRoot(p, "")
	}
	if !r.isolated && app == model.MiMo {
		e := r.ctx.Env
		for _, c := range []struct{ env, path, child string }{{"MIMOCODE_HOME", e.MiMoHome, "data"}, {"XDG_DATA_HOME", e.XDGDataHome, "mimocode"}} {
			raw := strings.TrimSpace(c.path)
			if raw == "" {
				continue
			}
			if !filepath.IsAbs(raw) {
				if cfg.Enabled && cfg.AutoDiscover {
					r.miMoIgnoredEnv = append(r.miMoIgnoredEnv, c.env)
				}
				r.attachToDefaults(app, c.env+" 需要绝对路径，已忽略")
				continue
			}
			base = filepath.Join(raw, c.child)
			addRoot(filepath.Join(base, "mimocode.db"), c.env)
			break
		}
		if p := strings.TrimSpace(e.MiMoDB); p != "" && p != ":memory:" {
			switch {
			case filepath.IsAbs(p):
				add(p, "MIMOCODE_DB")
			case base != "" && filepath.IsLocal(p) && filepath.Clean(p) != ".":
				add(filepath.Join(base, p), "MIMOCODE_DB")
			default:
				if cfg.Enabled && cfg.AutoDiscover {
					r.miMoIgnoredEnv = append(r.miMoIgnoredEnv, "MIMOCODE_DB")
				}
				r.attachToDefaults(app, "MIMOCODE_DB 无法定位到数据根内，已忽略")
			}
		}
	}
	if !r.isolated && app == model.OpenCode {
		e := r.ctx.Env
		if x := strings.TrimSpace(e.XDGDataHome); x != "" {
			if filepath.IsAbs(x) {
				base = filepath.Join(x, "opencode")
				addRoot(filepath.Join(base, databaseName(app)), "XDG_DATA_HOME")
			} else {
				if cfg.Enabled && cfg.AutoDiscover {
					r.openCodeIgnoredEnv = append(r.openCodeIgnoredEnv, "XDG_DATA_HOME")
				}
				r.attachToDefaults(app, "XDG_DATA_HOME 需要绝对路径，已忽略")
			}
		}
		if db := strings.TrimSpace(e.OpenCodeDB); db != "" && db != ":memory:" {
			switch {
			case filepath.IsAbs(db):
				add(db, "OPENCODE_DB")
			case base != "" && filepath.IsLocal(db) && filepath.Clean(db) != ".":
				add(filepath.Join(base, db), "OPENCODE_DB")
			default:
				if cfg.Enabled && cfg.AutoDiscover {
					r.openCodeIgnoredEnv = append(r.openCodeIgnoredEnv, "OPENCODE_DB")
				}
				r.attachToDefaults(app, "OPENCODE_DB 无法定位到数据根内，已忽略")
			}
		}
	}
	for _, p := range cfg.AdditionalPaths {
		if !r.add(app, RootOrigin{Kind: ManualOrigin, ConfigPath: p.Path, Enabled: p.Enabled}, "", true, nil, false) {
			r.attachToDefaults(app, isolationDiagnostic(p.Path, false))
		}
	}
}
