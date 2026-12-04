//go:build !acceptance

package main

import "github.com/ywltby/tokenscope/internal/core/acceptance"

func configureAcceptance(_ *acceptance.Config) error { return nil }
