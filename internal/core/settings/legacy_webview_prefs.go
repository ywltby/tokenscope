package settings

import (
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func levelDBPath(webview string) string {
	return filepath.Join(webview, "EBWebView", "Default", "Local Storage", "leveldb")
}

// MigrateLegacyWebViewPrefs attempts a read-only migration after current
// paired consent. A temporary source failure leaves TOML byte-for-byte intact
// so the startup operation can be retried.
func MigrateLegacyWebViewPrefs(path string, cfg *acceptance.Config) (bool, error) {
	return migrateLegacyPrefs(path, func() (string, error) {
		return legacyStorageDir(cfg)
	}, readLegacyLocalStorage)
}

func migrateLegacyPrefs(path string, locate func() (string, error), read func(string) (map[string]string, error)) (bool, error) {
	release, err := lockSettings(path)
	if err != nil {
		return false, err
	}
	defer release()
	// Read real TOML only. Never import settings.json to open this gate.
	s, err := loadTOML(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if s.consentState() != ConsentGranted || s.UI != nil && s.UI.LegacyUIPrefsMigrated {
		return false, nil
	}
	source, err := locate()
	if err != nil {
		return false, err
	}
	prefs, err := read(source)
	if err != nil {
		return false, err
	}
	if s.UI == nil {
		s.UI = &UISettings{}
	}
	if s.UI.Theme == nil {
		switch theme := prefs["tokenscope-theme"]; theme {
		case "light", "dark", "system":
			s.UI.Theme = &theme
		}
	}
	if raw, ok := prefs["tokenscope-token-colors"]; ok && s.UI.TokenColors == nil {
		s.UI.TokenColors = legacyTokenColors(raw)
	}
	if raw, ok := prefs["tokenscope-view-filters"]; ok && s.UI.ViewFilters == nil {
		s.UI.ViewFilters = legacyViewFilters(raw)
	}
	if raw, ok := prefs["tokenscope-tz"]; ok &&
		(s.Timezone == nil || trimLegacyTimezone(*s.Timezone) == "") &&
		validLegacyTimeZone(raw) {
		s.Timezone = &raw
	}
	s.UI.LegacyUIPrefsMigrated = true
	if err := saveLocked(path, "legacy_ui_prefs_migration", s); err != nil {
		return false, err
	}
	return true, nil
}

func validLegacyTimeZone(name string) bool {
	if name == "local" {
		return true
	}
	// v0.11.0 treated the browser value as-is, and used the TOML writer
	// to confirm it was an IANA name. Do not resolve the host's zone here.
	if strings.EqualFold(name, "local") {
		return false
	}
	_, _, err := timeutil.ResolveTZ(&name)
	return err == nil
}

func stringField(fields map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(fields[key], &value)
	return value
}

var hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func legacyTokenColors(raw string) map[string]string {
	var data map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &data) != nil {
		return nil
	}
	out := make(map[string]string)
	for _, key := range [...]string{"input", "output", "cache_write", "cache_read"} {
		if value := stringField(data, key); hexColor.MatchString(value) {
			out[key] = strings.ToUpper(value)
		}
	}
	return out
}

func legacyViewFilters(raw string) *ViewFilters {
	out := &ViewFilters{By: "day", Agent: "all", RollupsMode: "auto"}
	var data map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &data) != nil {
		return out
	}
	switch by := stringField(data, "by"); by {
	case "day", "model", "project", "agent":
		out.By = by
	}
	if agent := stringField(data, "agent"); agent != "all" {
		if _, err := model.ParseAgentKind(agent); err == nil {
			out.Agent = agent
		}
	}
	if stringField(data, "rollupsMode") == "detail_only" {
		out.RollupsMode = "detail_only"
	}
	out.Preset = legacyRangePreset(data["preset"])
	var drill map[string]json.RawMessage
	if json.Unmarshal(data["drill"], &drill) == nil {
		kind, key := stringField(drill, "type"), stringField(drill, "key")
		if key != "" && (kind == "day" || kind == "model" || kind == "project") {
			out.Drill = &EventDrill{Type: kind, Key: key, Label: stringField(drill, "label")}
		}
	}
	var version *uint32
	if json.Unmarshal(data["modelKeyVersion"], &version) == nil {
		out.ModelKeyVersion = version
	}
	return out
}

var presetMinute = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$`)

func legacyRangePreset(raw json.RawMessage) *RangePreset {
	var data map[string]json.RawMessage
	if json.Unmarshal(raw, &data) != nil {
		return nil
	}
	switch stringField(data, "kind") {
	case "days":
		switch n := legacyPresetNumber(data["days"]); n {
		case 1, 7, 14, 30:
			return &RangePreset{Kind: "days", Days: uint32(n)}
		}
	case "rolling":
		if legacyPresetNumber(data["hours"]) == 24 {
			return &RangePreset{Kind: "rolling", Hours: 24}
		}
	case "custom":
		start, end := stringField(data, "start"), stringField(data, "end")
		if presetMinute.MatchString(start) && (end == "now" || presetMinute.MatchString(end)) {
			return &RangePreset{Kind: "custom", Start: start, End: end}
		}
	}
	return nil
}

func legacyPresetNumber(raw json.RawMessage) float64 {
	var num float64
	if json.Unmarshal(raw, &num) == nil {
		return num
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err == nil {
			return value
		}
	}
	return 0
}
