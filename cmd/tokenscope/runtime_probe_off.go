//go:build !acceptance

package main

import "github.com/ywltby/tokenscope/internal/core/acceptance"

func newRuntimeProbe(*acceptance.Config) (*runtimeProbe, error) { return &runtimeProbe{}, nil }
