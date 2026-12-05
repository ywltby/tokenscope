//go:build !acceptance

package autostart

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"golang.org/x/sys/windows/registry"
)

const (
	runKey        = `Software\Microsoft\Windows\CurrentVersion\Run`
	approvalKey   = `Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`
	runLegacyName = "TokenScope"
	runNativeName = "io.github.ywltby.tokenscope"
	loginArgument = "--mygo-opened-at-login"
)

type startupRegistry interface {
	readRun(string) (string, bool, error)
	writeRun(string, string) error
	removeRun(string) error
	readApproval(string) ([]byte, error)
	writeApproval(string, []byte) error
}

type windowsBackend struct {
	command string
	reg     startupRegistry
}

func newBackend(exe string, _ *acceptance.Config) (backend, error) {
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return newWindowsBackend(exe, userStartupRegistry{})
}

func newWindowsBackend(exe string, reg startupRegistry) (windowsBackend, error) {
	if !filepath.IsAbs(exe) || !strings.EqualFold(filepath.Ext(exe), ".exe") ||
		strings.ContainsAny(exe, "\x00\"\r\n") {
		return windowsBackend{}, errors.New("自启目标必须是绝对可执行文件路径")
	}
	// Match MyGo's packaged Windows login command even for a plain Go
	// build, where App.SetOpenAtLogin would fall back to App.Name().
	command := `"` + filepath.Clean(exe) + `" ` + loginArgument
	return windowsBackend{command: command, reg: reg}, nil
}

func (b windowsBackend) legacyRegistered() (bool, error) {
	command, ok, err := b.reg.readRun(runLegacyName)
	if err != nil || !ok {
		return false, err
	}
	// Tauri supplied an absolute executable path and no arguments. Its
	// auto-launch backend appended a space, including after unquoted paths
	// with spaces. Accept both that form and a quoted executable.
	target := strings.TrimSpace(command)
	if len(target) >= 2 && target[0] == '"' && target[len(target)-1] == '"' {
		target = target[1 : len(target)-1]
	}
	return filepath.IsAbs(target) && !strings.ContainsAny(target, "\x00\"\r\n") &&
		strings.EqualFold(filepath.Base(target), "tokenscope.exe"), nil
}

func (b windowsBackend) status() (bool, error) {
	command, registered, err := b.reg.readRun(runNativeName)
	if err != nil {
		return false, err
	}
	name := runNativeName
	if registered {
		if !b.matchesNative(command) {
			return false, nil
		}
	} else {
		name = runLegacyName
		registered, err = b.legacyRegistered()
		if err != nil || !registered {
			return false, err
		}
	}
	state, err := b.reg.readApproval(name)
	return err == nil && !disabledByTaskManager(state), err
}

func disabledByTaskManager(state []byte) bool {
	return len(state) != 0 && state[0]&1 == 1
}

func (b windowsBackend) matchesNative(command string) bool {
	return strings.EqualFold(strings.TrimSpace(command), b.command)
}

func (b windowsBackend) migrate() error {
	legacy, err := b.legacyRegistered()
	if err != nil || !legacy {
		return err
	}
	command, registered, err := b.reg.readRun(runNativeName)
	if err != nil {
		return err
	}
	if registered && !b.matchesNative(command) {
		return errors.New("新版自启项指向其他安装，保留原有注册")
	}
	if !registered {
		state, err := b.reg.readApproval(runLegacyName)
		if err != nil {
			return err
		}
		if !disabledByTaskManager(state) {
			state = nil
		}
		// Transfer a Task Manager opt-out before publishing the new Run
		// value. Never remove the legacy command before the write succeeds.
		if err := b.reg.writeApproval(runNativeName, state); err != nil {
			return err
		}
		if err := b.reg.writeRun(runNativeName, b.command); err != nil {
			return err
		}
	}
	return b.reg.removeRun(runLegacyName)
}

func (b windowsBackend) set(enabled bool) error {
	legacy, err := b.legacyRegistered()
	if err != nil {
		return err
	}
	if enabled {
		err = b.reg.writeRun(runNativeName, b.command)
	} else {
		err = b.reg.removeRun(runNativeName)
	}
	if err != nil {
		return err
	}
	// An explicit preference change supersedes a previous Task Manager
	// choice, as in MyGo's Windows login API.
	if err := b.reg.writeApproval(runNativeName, nil); err != nil {
		return err
	}
	if legacy {
		return b.reg.removeRun(runLegacyName)
	}
	return nil
}

type userStartupRegistry struct{}

func (userStartupRegistry) readRun(name string) (string, bool, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer key.Close()
	value, _, err := key.GetStringValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return "", false, nil
	}
	return value, err == nil, err
}

func (userStartupRegistry) writeRun(name, command string) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.SetStringValue(name, command)
}

func (userStartupRegistry) removeRun(name string) error {
	return deleteRegistryValue(runKey, name)
}

func (userStartupRegistry) readApproval(name string) ([]byte, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, approvalKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer key.Close()
	value, _, err := key.GetBinaryValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	return value, err
}

func (userStartupRegistry) writeApproval(name string, state []byte) error {
	if state == nil {
		return deleteRegistryValue(approvalKey, name)
	}
	key, _, err := registry.CreateKey(registry.CURRENT_USER, approvalKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.SetBinaryValue(name, state)
}

func deleteRegistryValue(path, name string) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, path, registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer key.Close()
	if err := key.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("删除 %s：%w", name, err)
	}
	return nil
}
