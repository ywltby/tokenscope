package views

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPrivacyExitPromptRemainsUntilDecisionWhenStartupBecomesReady(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	g := privacy.NewGate(privacy.Options[Business]{SettingsPath: path, Initialize: func(context.Context) (*Business, error) { return &Business{}, nil }})
	g.Bootstrap(t.Context())
	v := NewRoot(RootOptions{Gate: g, Context: t.Context()})
	tt := newViewTester(v.Render, 980, 620)
	tt.SetLocale("en")
	click(t, tt, "Decline and exit")
	if _, err := g.Accept(t.Context()); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	present(t, tt, "Exit TokenScope?")
	absent(t, tt, "Usage summary")
	click(t, tt, "Cancel")
	present(t, tt, "Usage summary")
	if v.ClosePromptOpen() {
		t.Fatal("close remained single-flight after cancel")
	}
}
