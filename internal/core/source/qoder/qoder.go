// Package qoder reads the token usage ledger stored in the encrypted
// state.json beside each Qoder and Qoder CN session transcript.
//
// The AES-256-GCM master key is not part of TokenScope. It is recovered at
// runtime from the installed worker runtime, so installations with a rotated
// or machine-specific key remain readable without a code change.
package qoder

import (
	"errors"
	"os"
	"path/filepath"
)

// App identifies the installed Qoder product family.
type App string

const (
	AppQoder   App = "qoder"
	AppQoderCN App = "qoder-cn"
)

var (
	ErrUnsupportedApp         = errors.New("不支持的 Qoder 应用")
	ErrProjectRootUnavailable = errors.New("缺少 Qoder 项目根目录")
	ErrMalformedState         = errors.New("Qoder state.json 结构无效")
	ErrUsageUnavailable       = errors.New("Qoder state.json 未包含用量段")
	ErrAmbiguousUsage         = errors.New("Qoder state.json 包含多个用量段")
	ErrDecryptionFailed       = errors.New("Qoder state.json 解密认证失败")
	ErrMasterKeyUnavailable   = errors.New("未找到 Qoder 会话状态主密钥")
)

func (a App) validate() error {
	switch a {
	case AppQoder, AppQoderCN:
		return nil
	default:
		return ErrUnsupportedApp
	}
}

func (a App) configDirName() (string, error) {
	if err := a.validate(); err != nil {
		return "", err
	}
	if a == AppQoderCN {
		return ".qoder-cn", nil
	}
	return ".qoder", nil
}

// DefaultConfigDir returns the Qoder configuration directory under home.
func DefaultConfigDir(home string, app App) (string, error) {
	name, err := app.configDirName()
	if err != nil {
		return "", err
	}
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Join(home, name), nil
}

// DefaultProjectsRoot returns the session projects directory under home.
func DefaultProjectsRoot(home string, app App) (string, error) {
	configDir, err := DefaultConfigDir(home, app)
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "projects"), nil
}

// DefaultInstallRoots returns candidate installation directories discovered
// from the OS installation records and standard locations.
func DefaultInstallRoots(app App) ([]string, error) {
	if err := app.validate(); err != nil {
		return nil, err
	}
	if !localInstallAllowed {
		return nil, nil
	}
	return defaultInstallRoots(app), nil
}
