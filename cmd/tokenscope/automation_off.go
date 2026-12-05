//go:build !acceptance

package main

import "github.com/ywltby/tokenscope/internal/core/acceptance"

func validateAcceptanceEntry() (*acceptance.Config, error) { return nil, nil }
