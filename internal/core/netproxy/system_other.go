//go:build !windows

package netproxy

import (
	"context"
	"net/url"
)

func resolveSystem(context.Context, *url.URL) (*url.URL, error) { return nil, nil }
