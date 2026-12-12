//go:build !windows

package main

import "github.com/egoist/mygo"

func syncNativeFrame(*mygo.Window, bool) {}
