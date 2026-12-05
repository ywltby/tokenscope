//go:build !acceptance || !windows

package main

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/egoist/mygo"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

func requestInstance(cfg *acceptance.Config, show func()) (func(), bool, error) {
	if cfg != nil {
		// Native acceptance on non-Windows must not forward to a release
		// instance running under the same desktop account.
		sum := sha256.Sum256([]byte(cfg.Root))
		mygo.App.SetName("TokenScope-acceptance-" + hex.EncodeToString(sum[:8]))
	}
	off := mygo.App.OnSecondInstance(func([]string, string) { show() })
	return off, mygo.App.RequestSingleInstanceLock(), nil
}
