//go:build !windows

package e2e

import "os/exec"

func noLaunchConsole(*exec.Cmd) {}
func hasProcessWindow(int) bool { return false }

func isSharingViolation(error) bool { return false }
