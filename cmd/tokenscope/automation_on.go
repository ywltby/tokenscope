//go:build acceptance

package main

import (
	"os"

	// The original plugin binds during init. The acceptance driver must
	// call the shared preflight before it launches this binary.
	_ "github.com/egoist/mygo/plugins/automation"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

func validateAcceptanceEntry() error {
	_, err := acceptance.ValidateAcceptanceEnv(os.Getenv("TOKENSCOPE_ACCEPTANCE_ROOT"), os.Getenv("MYGO_AUTOMATION"), acceptance.AfterPluginInit)
	return err
}
