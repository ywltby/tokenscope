package controller

import (
	"maps"
	"regexp"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

var colorKeys = [4]string{"input", "output", "cache_write", "cache_read"}
var colorHex = regexp.MustCompile("^#[0-9a-fA-F]{6}$")

func cloneViewFilters(src *settings.ViewFilters) *settings.ViewFilters {
	if src == nil {
		return nil
	}
	out := *src
	if src.Preset != nil {
		v := *src.Preset
		out.Preset = &v
	}
	if src.Drill != nil {
		v := *src.Drill
		out.Drill = &v
	}
	if src.ModelKeyVersion != nil {
		v := *src.ModelKeyVersion
		out.ModelKeyVersion = &v
	}
	return &out
}

func (c *SettingsController) adoptPreferences(value settings.Settings, fence settingsReadFence) {
	get := func(p *string, fallback string) string {
		if p == nil || *p == "" {
			return fallback
		}
		return *p
	}
	tz := get(value.Timezone, "Asia/Shanghai")
	if _, _, err := timeutil.ResolveTZ(&tz); err != nil {
		tz = "Asia/Shanghai"
	}
	c.timezone.adopt(tz, fence.timezone)
	lang := get(value.Language, "")
	switch lang {
	case "zh-CN", "zh-Hans":
		lang = "zh-Hans"
	case "en-US", "en":
		lang = "en"
	default:
		lang = ""
	}
	c.language.adopt(lang, fence.language)
	theme, colors := "system", [4]string{}
	var filters *settings.ViewFilters
	if value.UI != nil {
		switch get(value.UI.Theme, "system") {
		case "light", "dark":
			theme = *value.UI.Theme
		}
		for i, key := range colorKeys {
			if color := value.UI.TokenColors[key]; colorHex.MatchString(color) {
				colors[i] = strings.ToUpper(color)
			}
		}
		filters = cloneViewFilters(value.UI.ViewFilters)
	}
	c.theme.adopt(theme, fence.theme)
	c.colors.adopt(colors, fence.colors)
	c.filters.adopt(filters, fence.filters)
}

func prefs(s *settings.Settings) *settings.UISettings {
	if s.UI == nil {
		s.UI = &settings.UISettings{}
	}
	return s.UI
}

var queuedPreference = writeOptions{queue: true, optimistic: true, skipSettled: true}

func (c *SettingsController) SetTheme(name string) <-chan struct{} {
	switch name {
	case "system", "light", "dark":
	default:
		return nil
	}
	return beginSettingWrite(c, &c.theme, name, queuedPreference, func(s *settings.Settings, v string) { prefs(s).Theme = &v })
}

func (c *SettingsController) SetLanguage(tag string) <-chan struct{} {
	if tag != "zh-Hans" && tag != "en" {
		return nil
	}
	return beginSettingWrite(c, &c.language, tag, queuedPreference, func(s *settings.Settings, next string) {
		stored := "en-US"
		if next == "zh-Hans" {
			stored = "zh-CN"
		}
		s.Language = &stored
	})
}

func (c *SettingsController) SetTimezone(tz string) <-chan struct{} {
	if _, _, err := timeutil.ResolveTZ(&tz); err != nil {
		return nil
	}
	return beginSettingWrite(c, &c.timezone, tz, queuedPreference, func(s *settings.Settings, v string) { s.Timezone = &v })
}

func (c *SettingsController) SetTokenColors(values [4]string) <-chan struct{} {
	for i, v := range values {
		if v != "" && !colorHex.MatchString(v) {
			return nil
		}
		values[i] = strings.ToUpper(v)
	}
	return beginSettingWrite(c, &c.colors, values, queuedPreference, func(s *settings.Settings, v [4]string) {
		p := prefs(s)
		p.TokenColors = maps.Clone(p.TokenColors)
		if p.TokenColors == nil {
			p.TokenColors = map[string]string{}
		}
		for i, key := range colorKeys {
			if v[i] == "" {
				delete(p.TokenColors, key)
			} else {
				p.TokenColors[key] = v[i]
			}
		}
	})
}

func (c *SettingsController) SetViewFilters(filters settings.ViewFilters) <-chan struct{} {
	value := cloneViewFilters(&filters)
	return beginSettingWrite(c, &c.filters, value, queuedPreference, func(s *settings.Settings, v *settings.ViewFilters) {
		prefs(s).ViewFilters = cloneViewFilters(v)
	})
}

// ResetSourceToDefault leaves all settings writes in the application's
// transaction layer and fences reads that started before the reset.
func (c *SettingsController) ResetSourceToDefault(agent model.AgentKind) <-chan struct{} {
	c.mu.Lock()
	s := c.sources[agent]
	if s == nil || c.deps.ResetSource == nil || !s.hasLegacyCustom || s.enabled.state.Saving || s.resetDone != nil {
		c.mu.Unlock()
		return nil
	}
	done := make(chan struct{})
	s.resetDone, s.resetError = done, nil
	c.epoch++
	s.enabled.revision = c.epoch
	s.resetRevision = c.epoch
	c.mu.Unlock()
	c.invalidate()
	go func() {
		defer close(done)
		err := c.deps.ResetSource(agent)
		c.mu.Lock()
		c.epoch++
		s.enabled.revision = c.epoch
		s.resetRevision = c.epoch
		s.resetDone, s.resetError = nil, err
		if err == nil {
			s.hasLegacyCustom = false
		}
		c.mu.Unlock()
		c.invalidate()
		if err == nil {
			<-c.Refresh()
		}
	}()
	return done
}
