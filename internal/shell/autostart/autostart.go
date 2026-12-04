// Package autostart manages the login preference after the privacy gate.
package autostart

import (
	"fmt"
	"sync"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

type backend interface {
	status() (bool, error)
	set(bool) error
	migrate() error
}

// Manager serializes updates and reads of the application-owned login state.
type Manager struct {
	mu      sync.Mutex
	backend backend
}

// New selects the login backend at compile time. An acceptance build requires
// the entrypoint's preflight proof and cannot use the system login settings.
func New(exe string, cfg *acceptance.Config) (*Manager, error) {
	backend, err := newBackend(exe, cfg)
	if err != nil {
		return nil, err
	}
	return &Manager{backend: backend}, nil
}

func (m *Manager) Status() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	enabled, err := m.backend.status()
	if err != nil {
		return false, fmt.Errorf("读取开机自启状态：%w", err)
	}
	return enabled, nil
}

func (m *Manager) Set(enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.backend.set(enabled); err != nil {
		return fmt.Errorf("设置开机自启：%w", err)
	}
	return nil
}

func (m *Manager) Migrate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.backend.migrate(); err != nil {
		return fmt.Errorf("迁移旧版开机自启：%w", err)
	}
	return nil
}
