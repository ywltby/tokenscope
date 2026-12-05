package settings

import "github.com/ywltby/tokenscope/internal/core/acceptance"

func recordSettingsWrite(path, origin string) error {
	return acceptance.RecordPath("settings_write", path, map[string]any{"origin": origin})
}
