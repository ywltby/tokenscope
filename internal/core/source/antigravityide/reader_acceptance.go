//go:build acceptance

package antigravityide

import "context"

// This key belongs only to the synthetic fixture, never to a real application.
func isolatedReader(ctx context.Context) (context.Context, error) {
	return WithConversationKey(ctx, []byte("TokenScope:IDE:test-only:v1:0000")), nil
}
