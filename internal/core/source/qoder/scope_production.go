//go:build !acceptance

package qoder

import "testing"

// The ordinary Go test binary also builds this file, including when qoder
// is used by another package's tests. A synthetic HOME cannot isolate HKLM.
var localInstallAllowed = !testing.Testing()

func recordScope(App, ReaderScope, string) error { return nil }
