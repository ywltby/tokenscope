package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

type runtimeProbe struct {
	name    string
	cfg     *acceptance.Config
	expired atomic.Uint32
}

func (p *runtimeProbe) marker(name string) (bool, error) {
	if p == nil || p.cfg == nil || p.name == "" {
		return false, nil
	}
	path, err := p.cfg.CheckedPath(filepath.Join(p.cfg.Root, name))
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("acceptance marker %q is not an ordinary file", name)
	}
	return true, nil
}

func (p *runtimeProbe) wait(ctx context.Context, name, event string) error {
	has, err := p.marker(name)
	if err != nil || !has {
		return err
	}
	release := name + "-released"
	if released, err := p.marker(release); err != nil || released {
		return err
	}
	if err := acceptance.Record(event, nil); err != nil {
		return err
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		// Never rename the file being checked. On Windows that could
		// remove it between Lstat and the single-link handle check.
		released, err := p.marker(release)
		if err != nil || released {
			return err
		}
	}
}

func (p *runtimeProbe) reject(name, event, message string) error {
	has, err := p.marker(name)
	if err != nil || !has {
		return err
	}
	return errors.Join(errors.New(message), acceptance.Record(event, nil))
}

func (p *runtimeProbe) settingsLoad(ctx context.Context, base func() (settings.Settings, error)) func() (settings.Settings, error) {
	if p.name != "settings-probe" {
		return base
	}
	return func() (settings.Settings, error) {
		value, err := base()
		if err != nil {
			return value, err
		}
		rejectErr := p.reject("settings-read-fail", "settings_read_rejected", "Synthetic settings read failure")
		waitErr := p.wait(ctx, "settings-read-hold", "settings_read_waiting")
		if waitErr != nil {
			return settings.Settings{}, waitErr
		}
		if rejectErr != nil {
			return settings.Settings{}, errors.Join(rejectErr, acceptance.Record("settings_read_finished_with_error", nil))
		}
		if err := acceptance.Record("settings_read_completed", nil); err != nil {
			return settings.Settings{}, err
		}
		return value, nil
	}
}
