package e2e

import (
	"encoding/json"
	"testing"
)

func TestTrayObservationAccountsForPreExistingDisplayEntriesAndStillRequiresKnownOwner(t *testing.T) {
	value := func(n int) *int { return &n }
	owner := json.RawMessage(`{"hwnd":"11","uid":44}`)
	base := trayObservation{Display: value(18)}
	before := trayObservation{Display: value(19), Owner: value(1), Icons: []json.RawMessage{owner}}
	after := before
	c := &Case{details: map[string]any{}}
	if err := assessTray(c, base, before, after); err != nil {
		t.Fatal(err)
	}
	if len(c.pending) != 0 {
		t.Fatalf("unexpected pending with unchanged owned icon: %v", c.pending)
	}
	after.Icons = []json.RawMessage{json.RawMessage(`{"hwnd":"99","uid":44}`)}
	c = &Case{details: map[string]any{}}
	if err := assessTray(c, base, before, after); err == nil {
		t.Fatal("same counts hid a changed owned HWND")
	}
}
