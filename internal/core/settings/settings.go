// Package settings stores the user's local configuration and consent.
package settings

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/netproxy"
)

const (
	SettingsFormatRevision       = 9
	PrivacyPolicyRevision  uint8 = 12
)

type AdditionalSourcePath struct {
	Path    string `toml:"path"`
	Enabled bool   `toml:"enabled"`
}

type SourceConfig struct {
	Enabled           bool
	Dir               *string
	AutoDiscover      bool
	ExcludedAutoPaths []string
	AdditionalPaths   []AdditionalSourcePath
	LegacyFormat      bool
}

func DefaultSourceConfig() SourceConfig {
	return SourceConfig{Enabled: true, AutoDiscover: true}
}

func DefaultSourceConfigFor(agent model.AgentKind) SourceConfig {
	config := DefaultSourceConfig()
	if agent == model.AntigravityIDE {
		config.Enabled = false
	}
	return config
}

type AgentSources struct {
	Claude          *SourceConfig
	Codex           *SourceConfig
	WorkBuddy       *SourceConfig
	WorkBuddyAI     *SourceConfig
	AntigravityCLI  *SourceConfig
	AntigravityIDE  *SourceConfig
	CodeBuddyCLI    *SourceConfig
	ZCode           *SourceConfig
	DeepSeekHarness *SourceConfig
	MiMo            *SourceConfig
	Qoder           *SourceConfig
	QoderCN         *SourceConfig
	OpenCode        *SourceConfig
}

var sources = []struct {
	key   string
	agent model.AgentKind
}{
	{"claude", model.ClaudeCode},
	{"codex", model.Codex},
	{"workbuddy", model.WorkBuddy},
	{"workbuddy_ai", model.WorkBuddyAI},
	{"antigravity_cli", model.AntigravityCLI},
	{"antigravity_ide", model.AntigravityIDE},
	{"codebuddy_cli", model.CodeBuddyCLI},
	{"zcode", model.ZCode},
	{"deepseek_harness", model.DeepSeekHarness},
	{"mimo", model.MiMo},
	{"qoder", model.Qoder},
	{"qoder_cn", model.QoderCN},
	{"opencode", model.OpenCode},
}

func (s *AgentSources) slot(agent model.AgentKind) **SourceConfig {
	switch agent {
	case model.ClaudeCode:
		return &s.Claude
	case model.Codex:
		return &s.Codex
	case model.WorkBuddy:
		return &s.WorkBuddy
	case model.WorkBuddyAI:
		return &s.WorkBuddyAI
	case model.AntigravityCLI:
		return &s.AntigravityCLI
	case model.AntigravityIDE:
		return &s.AntigravityIDE
	case model.CodeBuddyCLI:
		return &s.CodeBuddyCLI
	case model.ZCode:
		return &s.ZCode
	case model.DeepSeekHarness:
		return &s.DeepSeekHarness
	case model.MiMo:
		return &s.MiMo
	case model.Qoder:
		return &s.Qoder
	case model.QoderCN:
		return &s.QoderCN
	case model.OpenCode:
		return &s.OpenCode
	}
	return nil
}

type Settings struct {
	PrivacyPolicyAccepted bool
	PrivacyPolicyRevision *uint8
	UserAgreementAccepted bool
	UserAgreementRevision *uint8
	PriceAutoSync         bool
	Proxy                 netproxy.Config
	Sources               AgentSources
	CloseAction           *string
	Timezone              *string
	CollectIntervalSecs   *uint32
	Language              *string
	UI                    *UISettings
}

type UISettings struct {
	Theme                 *string           `toml:"theme,omitempty" json:"theme,omitempty"`
	TokenColors           map[string]string `toml:"token_colors,omitempty" json:"token_colors,omitempty"`
	ViewFilters           *ViewFilters      `toml:"view_filters,omitempty" json:"view_filters,omitempty"`
	LegacyUIPrefsMigrated bool              `toml:"legacy_ui_prefs_migrated,omitempty" json:"legacy_ui_prefs_migrated,omitempty"`
}

type ViewFilters struct {
	By              string       `toml:"by"`
	Agent           string       `toml:"agent"`
	Preset          *RangePreset `toml:"preset,omitempty"`
	RollupsMode     string       `toml:"rollups_mode"`
	Drill           *EventDrill  `toml:"drill,omitempty"`
	ModelKeyVersion *uint32      `toml:"model_key_version,omitempty"`
}

type RangePreset struct {
	Kind  string `toml:"kind"`
	Days  uint32 `toml:"days,omitempty"`
	Hours uint32 `toml:"hours,omitempty"`
	Start string `toml:"start,omitempty"`
	End   string `toml:"end,omitempty"`
}

type EventDrill struct {
	Type  string `toml:"type" json:"type"`
	Key   string `toml:"key" json:"key"`
	Label string `toml:"label,omitempty" json:"label,omitempty"`
}

func Default() Settings {
	return Settings{PriceAutoSync: true, Proxy: netproxy.Config{Mode: netproxy.System}}
}

func (s Settings) SourceConfig(agent model.AgentKind) SourceConfig {
	if p := s.Sources.slot(agent); p != nil && *p != nil {
		return **p
	}
	return DefaultSourceConfigFor(agent)
}

type ConsentState string

const (
	ConsentGranted       ConsentState = "granted"
	ConsentStaleRevision ConsentState = "stale_revision"
	ConsentNotGranted    ConsentState = "not_granted"
	ConsentMissing       ConsentState = "missing"
	ConsentUnreadable    ConsentState = "unreadable"
)

func (s Settings) consentState() ConsentState {
	if !s.PrivacyPolicyAccepted {
		return ConsentNotGranted
	}
	if s.PrivacyPolicyRevision == nil || *s.PrivacyPolicyRevision != PrivacyPolicyRevision ||
		!s.UserAgreementAccepted || s.UserAgreementRevision == nil || *s.UserAgreementRevision != PrivacyPolicyRevision {
		return ConsentStaleRevision
	}
	return ConsentGranted
}

// ReadConsent never imports the legacy JSON settings or supplies defaults as
// authorization. False, incomplete, old, and future revisions fail closed.
func ReadConsent(path string) (ConsentState, error) {
	s, err := loadTOML(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ConsentMissing, nil
	}
	if err != nil {
		return ConsentUnreadable, err
	}
	return s.consentState(), nil
}

// Windows can reject replacing an open file and opening a file during a
// replacement. Keep our TOML handles out of the replace window. This lock is
// separate from writeMu: an update loads settings before calling its mutator.
var tomlFileMu sync.RWMutex

func loadTOML(path string) (Settings, error) {
	tomlFileMu.RLock()
	data, err := os.ReadFile(path)
	tomlFileMu.RUnlock()
	if err != nil {
		return Settings{}, fmt.Errorf("读设置失败: %w", err)
	}
	doc, err := readTOML(data)
	if err != nil {
		return Settings{}, fmt.Errorf("解析设置 %q: %w", path, err)
	}
	result, err := decodeSettings(doc)
	if err != nil {
		return Settings{}, fmt.Errorf("解析设置 %q: %w", path, err)
	}
	return result, nil
}

// Load reads settings with explicit paths only. A legacy JSON file is read
// only when the TOML is absent and is not converted by this read.
func Load(path string) (Settings, error) {
	result, err := loadTOML(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return result, err
	}
	legacy := legacyPath(path)
	if legacy == "" {
		return Default(), nil
	}
	data, err := os.ReadFile(legacy)
	if errors.Is(err, fs.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return Settings{}, fmt.Errorf("读遗留设置失败: %w", err)
	}
	doc, err := readJSON(data)
	if err == nil {
		result, err = decodeSettings(doc)
	}
	if err != nil {
		return Settings{}, fmt.Errorf("遗留设置解析失败 %q: %w", legacy, err)
	}
	return result, nil
}

func legacyPath(path string) string {
	legacy := filepath.Join(filepath.Dir(path), "settings.json")
	if filepath.Clean(path) == legacy {
		return ""
	}
	return legacy
}

// All settings write paths share this transaction lock. The settings file is
// not read before acquiring it, so independent updates compose.
var writeMu sync.Mutex

func Update(path string, mutate func(*Settings) error) error {
	return update(path, "settings_update", mutate)
}

func update(path, origin string, mutate func(*Settings) error) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	s, err := Load(path)
	if err != nil {
		return err
	}
	before := s.Proxy
	if err := mutate(&s); err != nil {
		return err
	}
	if s.Proxy != before {
		proxy, err := s.Proxy.Normalized()
		if err != nil {
			return err
		}
		s.Proxy = proxy
	}
	return saveLocked(path, origin, s)
}

func AcceptPrivacyPolicy(path string) error {
	return update(path, "privacy_consent", func(s *Settings) error {
		policy, agreement := PrivacyPolicyRevision, PrivacyPolicyRevision
		s.PrivacyPolicyAccepted, s.UserAgreementAccepted = true, true
		s.PrivacyPolicyRevision, s.UserAgreementRevision = &policy, &agreement
		return nil
	})
}

func ResetSourceToDefault(path string, agent model.AgentKind) error {
	return Update(path, func(s *Settings) error {
		slot := s.Sources.slot(agent)
		if slot == nil {
			return fmt.Errorf("未知应用标识: %q", agent)
		}
		config := DefaultSourceConfigFor(agent)
		if *slot != nil {
			config.Enabled = (*slot).Enabled
		}
		*slot = &config
		return nil
	})
}

// EnsureTOML follows the same locking discipline as updates; first creation
// cannot replace a newer file produced by an application writer.
func EnsureTOML(path string) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if legacy := legacyPath(path); legacy != "" {
		if _, err := os.Stat(legacy); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return err
			}
			s, err := Load(path)
			if err != nil {
				return err
			}
			return saveLocked(path, "settings_legacy_migration", s)
		}
	}
	data := []byte(settingsTemplate)
	return writeSettingsFile(path, "settings_template", data)
}

func saveLocked(path, origin string, s Settings) error {
	body, err := toml.Marshal(encodeSettings(s))
	if err != nil {
		return fmt.Errorf("编码设置失败: %w", err)
	}
	if err := writeSettingsFile(path, origin, append([]byte(settingsHeader), body...)); err != nil {
		return err
	}
	if legacy := legacyPath(path); legacy != "" {
		// TOML is already durable. Failing to archive the legacy JSON does
		// not invalidate a successful write, and it will no longer be read.
		_ = os.Rename(legacy, legacy+".bak")
	}
	return nil
}

func writeSettingsFile(path, origin string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("创建设置目录失败: %w", err)
	}
	tomlFileMu.Lock()
	err := fsutil.AtomicWrite(path, data)
	tomlFileMu.Unlock()
	if err != nil {
		return fmt.Errorf("写设置失败: %w", err)
	}
	return recordSettingsWrite(path, origin)
}

// trimLegacyTimezone matches JavaScript String.trim for the v0.11.0
// timezone.ts migration branch. Unicode NEL is not ECMAScript whitespace.
func trimLegacyTimezone(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case '\t', '\n', '\v', '\f', '\r', ' ', '\u00a0', '\u1680', '\u2028', '\u2029',
			'\u202f', '\u205f', '\u3000', '\ufeff':
			return true
		}
		return r >= '\u2000' && r <= '\u200a'
	})
}
