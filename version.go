// Package tokenscope exposes build-time product identity to command entry points.
package tokenscope

import (
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"sync"
)

//go:embed mygo.json
var configJSON []byte

var configuredVersion = sync.OnceValues(func() (string, error) { return versionFromConfig(configJSON) })

// Version reports the version from the same configuration used by the packager.
func Version() (string, error) { return configuredVersion() }

func versionFromConfig(data []byte) (string, error) {
	var config struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return "", err
	}
	if config.Version == "" || strings.TrimSpace(config.Version) != config.Version {
		return "", errors.New("mygo.json has no valid application version")
	}
	return config.Version, nil
}
