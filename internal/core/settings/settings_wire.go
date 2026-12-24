package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/netproxy"
)

// fieldTable keeps key matching exact, even for consent. Decoding a struct
// directly would let Go decoders apply case-insensitive field aliases.
type fieldTable struct {
	meta *toml.MetaData
	toml map[string]toml.Primitive
	json map[string]json.RawMessage
}

func readTOML(data []byte) (fieldTable, error) {
	if !utf8.Valid(data) {
		return fieldTable{}, errors.New("设置不是 UTF-8")
	}
	var doc map[string]toml.Primitive
	md, err := toml.Decode(string(data), &doc)
	return fieldTable{meta: &md, toml: doc}, err
}

func readJSON(data []byte) (fieldTable, error) {
	if !utf8.Valid(data) {
		return fieldTable{}, errors.New("设置不是 UTF-8")
	}
	var doc map[string]json.RawMessage
	err := json.Unmarshal(data, &doc)
	if err == nil && doc == nil {
		err = errors.New("设置必须是 JSON 对象")
	}
	return fieldTable{json: doc}, err
}

func (f fieldTable) read(name string, dst any) (bool, error) {
	var err error
	if f.meta != nil {
		prim, exists := f.toml[name]
		if !exists {
			return false, nil
		}
		err = f.meta.PrimitiveDecode(prim, dst)
	} else {
		data, exists := f.json[name]
		if !exists || bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
			// Legacy optional fields use null to represent missing values.
			switch dst.(type) {
			case *bool, *string:
				if exists {
					return true, fmt.Errorf("%s 不允许为 null", name)
				}
			}
			return false, nil
		}
		err = json.Unmarshal(data, dst)
	}
	if err != nil {
		return true, fmt.Errorf("%s: %w", name, err)
	}
	return true, nil
}

func (f fieldTable) children(name string) (fieldTable, bool, error) {
	if f.meta != nil {
		var doc map[string]toml.Primitive
		ok, err := f.read(name, &doc)
		return fieldTable{meta: f.meta, toml: doc}, ok, err
	}
	var doc map[string]json.RawMessage
	ok, err := f.read(name, &doc)
	return fieldTable{json: doc}, ok, err
}

func (f fieldTable) array(name string) ([]fieldTable, bool, error) {
	if f.meta != nil {
		var raw []map[string]toml.Primitive
		ok, err := f.read(name, &raw)
		decoded := make([]fieldTable, len(raw))
		for i, entry := range raw {
			decoded[i] = fieldTable{meta: f.meta, toml: entry}
		}
		return decoded, ok, err
	}
	var raw []map[string]json.RawMessage
	ok, err := f.read(name, &raw)
	decoded := make([]fieldTable, len(raw))
	for i, entry := range raw {
		decoded[i] = fieldTable{json: entry}
	}
	return decoded, ok, err
}

type field struct {
	key string
	dst any
}

func (f fieldTable) readAll(fields ...field) error {
	for _, entry := range fields {
		if _, err := f.read(entry.key, entry.dst); err != nil {
			return err
		}
	}
	return nil
}

func decodeSettings(doc fieldTable) (Settings, error) {
	s := Default()
	if err := doc.readAll(
		field{"privacy_policy_accepted", &s.PrivacyPolicyAccepted},
		field{"privacy_policy_revision", &s.PrivacyPolicyRevision},
		field{"user_agreement_accepted", &s.UserAgreementAccepted},
		field{"user_agreement_revision", &s.UserAgreementRevision},
		field{"price_auto_sync", &s.PriceAutoSync},
		field{"close_action", &s.CloseAction},
		field{"timezone", &s.Timezone},
		field{"collect_interval_secs", &s.CollectIntervalSecs},
		field{"language", &s.Language},
		field{"ui", &s.UI},
	); err != nil {
		return Settings{}, err
	}
	// A bad proxy must not block consent, local collection or its own
	// settings page. Keep it unusable until the user explicitly repairs it.
	proxyErr := doc.readAll(field{"proxy_mode", &s.Proxy.Mode}, field{"proxy_address", &s.Proxy.Address})
	normalized, err := s.Proxy.Normalized()
	if proxyErr != nil || err != nil {
		s.Proxy = netproxy.Config{Mode: "invalid"}
	} else {
		s.Proxy = normalized
	}
	if s.CloseAction != nil && *s.CloseAction != "minimize" && *s.CloseAction != "quit" {
		return Settings{}, fmt.Errorf("未知关闭动作: %q", *s.CloseAction)
	}
	ds, ok, err := doc.children("sources")
	if err != nil {
		return Settings{}, err
	}
	if !ok {
		return s, nil
	}
	for _, entry := range sources {
		raw, exists, err := ds.children(entry.key)
		if err != nil {
			return Settings{}, err
		}
		if !exists {
			continue
		}
		src, err := decodeSource(raw, entry.agent)
		if err != nil {
			return Settings{}, fmt.Errorf("sources.%s: %w", entry.key, err)
		}
		*s.Sources.slot(entry.agent) = &src
	}
	return s, nil
}

func decodeSource(raw fieldTable, agent model.AgentKind) (SourceConfig, error) {
	c := DefaultSourceConfigFor(agent)
	if err := raw.readAll(field{"enabled", &c.Enabled}, field{"dir", &c.Dir}); err != nil {
		return SourceConfig{}, err
	}
	var autoValue *bool
	auto, err := raw.read("auto_discover", &autoValue)
	if err != nil {
		return SourceConfig{}, err
	}
	if autoValue != nil {
		c.AutoDiscover = *autoValue
	}
	excluded, err := raw.read("excluded_auto_paths", &c.ExcludedAutoPaths)
	if err != nil {
		return SourceConfig{}, err
	}
	paths, havePaths, err := raw.array("additional_paths")
	if err != nil {
		return SourceConfig{}, err
	}
	for _, entry := range paths {
		p := AdditionalSourcePath{Enabled: true}
		ok, err := entry.read("path", &p.Path)
		if err != nil {
			return SourceConfig{}, err
		}
		if !ok {
			return SourceConfig{}, errors.New("additional_paths 缺少 path")
		}
		if _, err := entry.read("enabled", &p.Enabled); err != nil {
			return SourceConfig{}, err
		}
		c.AdditionalPaths = append(c.AdditionalPaths, p)
	}
	c.LegacyFormat = c.Dir != nil && !auto && !excluded && !havePaths
	return c, nil
}

func addOptional[T any](doc map[string]any, name string, value *T) {
	if value != nil {
		doc[name] = *value
	}
}

func encodeSettings(s Settings) map[string]any {
	doc := map[string]any{
		"privacy_policy_accepted": s.PrivacyPolicyAccepted,
		"user_agreement_accepted": s.UserAgreementAccepted,
		"price_auto_sync":         s.PriceAutoSync,
	}
	addOptional(doc, "privacy_policy_revision", s.PrivacyPolicyRevision)
	addOptional(doc, "user_agreement_revision", s.UserAgreementRevision)
	if s.Proxy.Mode != "" && s.Proxy.Mode != netproxy.System {
		doc["proxy_mode"] = s.Proxy.Mode
		if s.Proxy.Mode == netproxy.Manual {
			doc["proxy_address"] = s.Proxy.Address
		}
	}
	addOptional(doc, "close_action", s.CloseAction)
	addOptional(doc, "timezone", s.Timezone)
	addOptional(doc, "collect_interval_secs", s.CollectIntervalSecs)
	addOptional(doc, "language", s.Language)
	addOptional(doc, "ui", s.UI)

	children := make(map[string]any)
	for _, entry := range sources {
		if c := *s.Sources.slot(entry.agent); c != nil {
			children[entry.key] = encodeSource(*c)
		}
	}
	if len(children) != 0 {
		doc["sources"] = children
	}
	return doc
}

func encodeSource(c SourceConfig) map[string]any {
	wire := map[string]any{"enabled": c.Enabled}
	// An unrelated save must not silently turn an old replacement directory
	// into default discovery by adding new-format fields.
	if c.LegacyFormat && c.Dir != nil && len(c.ExcludedAutoPaths) == 0 && len(c.AdditionalPaths) == 0 {
		wire["dir"] = *c.Dir
		return wire
	}
	wire["auto_discover"] = c.AutoDiscover
	wire["excluded_auto_paths"] = append([]string{}, c.ExcludedAutoPaths...)
	wire["additional_paths"] = append([]AdditionalSourcePath{}, c.AdditionalPaths...)
	return wire
}
