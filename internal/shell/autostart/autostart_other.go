//go:build !windows && !acceptance

package autostart

import (
	"github.com/egoist/mygo"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

type platformBackend struct{}

func newBackend(_ string, _ *acceptance.Config) (backend, error) {
	return platformBackend{}, nil
}

func (platformBackend) status() (bool, error)  { return mygo.App.OpenAtLogin(), nil }
func (platformBackend) set(enabled bool) error { return mygo.App.SetOpenAtLogin(enabled) }
func (platformBackend) migrate() error         { return nil }
