//go:build !acceptance

package antigravityide

import "context"

func isolatedReader(context.Context) (context.Context, error) { return nil, ErrUnsupportedInstallation }
