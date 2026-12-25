//go:build acceptance

package qoder

import "github.com/ywltby/tokenscope/internal/core/acceptance"

const localInstallAllowed = false

func recordScope(app App, scope ReaderScope, acceptanceRoot string) error {
	return acceptance.Record("qoder-scope", map[string]any{
		"app":             string(app),
		"scope":           uint8(scope),
		"acceptance_root": acceptanceRoot,
	})
}
