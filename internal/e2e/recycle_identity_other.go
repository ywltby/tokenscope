//go:build !windows

package e2e

import "errors"

func captureDirectoryIdentity(string) (directoryIdentity, error) {
	return directoryIdentity{}, errors.New("fixture recycling requires Windows directory identity")
}
