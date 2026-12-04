package ccsimport

import "github.com/ywltby/tokenscope/internal/core/acceptance"

// DefaultSourcePath derives the manual CCS import location for the build.
// It neither probes nor opens the source database.
func DefaultSourcePath() (string, error) { return acceptance.DefaultCCSSourcePath() }
