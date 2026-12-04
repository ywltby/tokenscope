//go:build !acceptance

package main

import "github.com/egoist/mygo/ui"

func (desktopProbe) render(*ui.Context) bool { return false }
