//go:build !windows

package settings

// Only the Windows installer can run a second settings writer.
func lockProcessSettings(string) (func(), error) { return func() {}, nil }
