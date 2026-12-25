//go:build !acceptance

package qoder

const localInstallAllowed = true

func recordScope(App, ReaderScope, string) error { return nil }
