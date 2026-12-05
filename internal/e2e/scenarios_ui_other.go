//go:build !windows

package e2e

import "fmt"

func uiHoldSettingsForRead(_ string) (func(), error) {
	return nil, fmt.Errorf("source save rejection requires real Windows sharing semantics")
}

func uiSystemReducedMotion() (bool, error) {
	return false, fmt.Errorf("Windows animation preference requires Windows")
}
